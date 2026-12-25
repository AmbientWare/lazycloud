package execution

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestOverdueAttemptsRetryThenFailAsTimeouts(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	spec := `{"retry_policy": {"max_attempts": 2}}`
	retried := runningAttempt(t, pool, spec, 2)
	exhausted := runningAttempt(t, pool, spec, 1)
	onTime := runningAttempt(t, pool, spec, 2)
	dbtest.Exec(t, pool, "update attempts set deadline_at = now() - interval '1 second' where id = any($1)",
		[]uuid.UUID{uuid.UUID(retried.attempt), uuid.UUID(exhausted.attempt)})

	if err := e.TimeOutAttempts(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if s := status(t, pool, retried.task); s != TaskQueued {
		t.Fatalf("task with attempts left is %s, want queued for a retry", s)
	}
	if s, kind := status(t, pool, exhausted.task), failureKind(t, pool, exhausted.task); s != TaskFailed || kind != FailureTimeout {
		t.Fatalf("exhausted task is %s (%q), want failed timeout", s, kind)
	}
	if s := status(t, pool, onTime.task); s != TaskRunning {
		t.Fatalf("attempt within its deadline: task %s, want running", s)
	}
	var timedOut int
	if err := pool.QueryRow(t.Context(), "select count(*) from attempts where state = 'timed_out'").Scan(&timedOut); err != nil {
		t.Fatal(err)
	}
	if timedOut != 2 {
		t.Fatalf("%d timed_out attempts, want 2", timedOut)
	}
}

func TestLostHostStopsItsContainersAndRetriesAttempts(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	lost := runningAttempt(t, pool, `{"retry_policy": {"max_attempts": 2}}`, 2)
	alive := runningAttempt(t, pool, `{"retry_policy": {"max_attempts": 2}}`, 2)
	dbtest.Exec(t, pool, "update hosts set last_seen_at = now() - interval '1 minute' where id = $1", uuid.UUID(lost.host))
	dbtest.Exec(t, pool, "update hosts set last_seen_at = now() + interval '1 hour' where id = $1", uuid.UUID(alive.host))
	dbtest.ServingServer(t, pool)

	if err := e.ReleaseLostHosts(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	var hostState, ctrState, stopReason, attemptState string
	err := pool.QueryRow(t.Context(), `
select h.state, c.state, coalesce(c.stop_reason, ''), a.state
from attempts a join containers c on c.id = a.container_id join hosts h on h.id = c.host_id
where a.id = $1`, uuid.UUID(lost.attempt)).Scan(&hostState, &ctrState, &stopReason, &attemptState)
	if err != nil {
		t.Fatal(err)
	}
	if hostState != "lost" || ctrState != string(ContainerStopped) || stopReason != string(StopHostLost) || attemptState != string(AttemptLost) {
		t.Fatalf("host %s, container %s (%s), attempt %s; want lost, stopped (host_lost), lost", hostState, ctrState, stopReason, attemptState)
	}
	if s := status(t, pool, lost.task); s != TaskQueued {
		t.Fatalf("task on the lost host is %s, want queued for a retry", s)
	}
	if s := status(t, pool, alive.task); s != TaskRunning {
		t.Fatalf("task on a live host is %s, want running", s)
	}
}

func TestNoHostIsLostUnlessAServerHasServedLongEnoughForHostsToReconnect(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	silent := runningAttempt(t, pool, `{"retry_policy": {"max_attempts": 2}}`, 2)
	dbtest.Exec(t, pool, "update hosts set last_seen_at = now() - interval '1 hour' where id = $1", uuid.UUID(silent.host))
	server := uuid.New()
	sweep := func() string {
		t.Helper()
		if err := e.ReleaseLostHosts(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		return dbtest.One[string](t, pool, "select state from hosts where id = $1", uuid.UUID(silent.host))
	}
	beat := func() {
		t.Helper()
		if err := compute.BeatServer(t.Context(), pool, server); err != nil {
			t.Fatal(err)
		}
	}
	serving := func(ago string) {
		t.Helper()
		dbtest.Exec(t, pool, "update server_heartbeats set serving_since = now() - $2::interval where server_id = $1", server, ago)
	}

	if state := sweep(); state != "online" {
		t.Fatalf("with no server up the silent host is %s, want online", state)
	}
	beat()
	if state := sweep(); state != "online" {
		t.Fatalf("with a server that just started the silent host is %s, want online", state)
	}
	serving("1 hour")
	dbtest.Exec(t, pool, "update server_heartbeats set seen_at = now() - interval '10 minutes' where server_id = $1", server)
	if state := sweep(); state != "online" {
		t.Fatalf("with a server that stopped beating the silent host is %s, want online", state)
	}
	if s := status(t, pool, silent.task); s != TaskRunning {
		t.Fatalf("task on the silent host is %s, want running", s)
	}
	beat()
	if state := sweep(); state != "online" {
		t.Fatalf("with a server whose heartbeat just returned after a gap the silent host is %s, want online", state)
	}
	serving("1 hour")
	beat()
	if state := sweep(); state != "lost" {
		t.Fatalf("with a server serving for an hour the silent host is %s, want lost", state)
	}
}

// A fleet container the fleet could not get a host for within the queue
// timeout, in the platform's account or a connected one, stops as a start
// failure naming why it waited, and its queued work fails at once; one
// younger, one a launched host will take, one waiting on the fleet's host
// limit and one pinned to a joined machine keep waiting. A release with a container on a host
// keeps its queued work when a stale pending one stops.
func TestPendingWorkFailsAfterTheQueueTimeout(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{}`)
	queueTasks(t, pool, f, 1, 0)
	pending := func(age time.Duration, wait string, host *uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at, capacity_wait, capacity_host_id)
values ($1, $2, (select workload_id from releases where id = $2), 'pending', 1, 1000, 1 << 29, now() - make_interval(secs => $3), nullif($4, ''), $5) returning id`,
			f.workspace, f.release, age.Seconds(), wait, host).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	timeout := compute.DefaultPolicy().QueueTimeout
	stale := pending(timeout+time.Minute, string(compute.WaitCooldown), nil)
	young := pending(timeout-time.Minute, string(compute.WaitCooldown), nil)
	launched := newHost(t, pool)
	dbtest.Exec(t, pool, "update hosts set provider = 'aws', phase = 'booting' where id = $1", launched)
	coming := pending(timeout+time.Minute, string(compute.WaitProvisioning), &launched)
	limited := pending(timeout+time.Minute, string(compute.WaitLimit), nil)
	served := deployedFunction(t, pool, `{}`)
	queueTasks(t, pool, served, 1, 0)
	dbtest.Exec(t, pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1 << 29, now(), now())`, served.workspace, served.release, launched)
	var spare uuid.UUID
	if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at, capacity_wait)
values ($1, $2, (select workload_id from releases where id = $2), 'pending', 1, 1000, 1 << 29, now() - make_interval(secs => $3), 'cooldown') returning id`,
		served.workspace, served.release, (timeout + time.Minute).Seconds()).Scan(&spare); err != nil {
		t.Fatal(err)
	}
	connected := deployedFunction(t, pool, `{}`)
	var account uuid.UUID
	if err := pool.QueryRow(t.Context(), `
with u as (insert into users (email) values ('c-' || gen_random_uuid() || '@example.com') returning id),
     conn as (insert into cloud_connections (account_id, aws_account_id, phase) select id, '111122223333', 'ready' from u returning id)
update workspaces set connection_id = conn.id from conn where workspaces.id = $1 returning conn.id`, connected.workspace).Scan(&account); err != nil {
		t.Fatal(err)
	}
	var theirs uuid.UUID
	if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at, capacity_wait)
values ($1, $2, (select workload_id from releases where id = $2), 'pending', 1, 1000, 1 << 29, now() - interval '1 hour', 'quota') returning id`, connected.workspace, connected.release).Scan(&theirs); err != nil {
		t.Fatal(err)
	}
	machine := deployedFunction(t, pool, `{"placement": {"machine": "studio"}}`)
	var pinned uuid.UUID
	if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at)
values ($1, $2, (select workload_id from releases where id = $2), 'pending', 1, 1000, 1 << 29, now() - interval '1 hour') returning id`, machine.workspace, machine.release).Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	slow := deployedFunction(t, pool, `{}`)
	slowHost := newHost(t, pool)
	stuck := readyContainer(t, pool, slow, slowHost, 0)
	starting := readyContainer(t, pool, slow, slowHost, 0)
	dbtest.Exec(t, pool, "update containers set state = 'starting', ready_at = null, assigned_at = now() - make_interval(secs => $2) where id = $1",
		stuck, (StartTimeout + time.Minute).Seconds())
	dbtest.Exec(t, pool, "update containers set state = 'starting', ready_at = null, assigned_at = now() - make_interval(secs => $2) where id = $1",
		starting, (StartTimeout - time.Minute).Seconds())

	if err := e.TimeOutStarts(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	var stuckReason string
	if err := pool.QueryRow(t.Context(), "select coalesce(stop_reason, '') from containers where id = $1", stuck).Scan(&stuckReason); err != nil {
		t.Fatal(err)
	}
	if stuckReason != string(StopStartFailed) {
		t.Errorf("reason %q; want the container starting past the start timeout stopped as start_failed", stuckReason)
	}
	if state := containerState(t, pool, starting); state != ContainerStarting {
		t.Errorf("container within the start timeout is %s, want starting", state)
	}
	var reason, message string
	if err := pool.QueryRow(t.Context(), "select coalesce(stop_reason, ''), coalesce(exit_message, '') from containers where id = $1", stale).
		Scan(&reason, &message); err != nil {
		t.Fatal(err)
	}
	if reason != string(StopStartFailed) || !strings.Contains(message, compute.WaitCooldown.Message()) {
		t.Fatalf("reason %q message %q; want the stale container stopped as start_failed naming its wait", reason, message)
	}
	if state := containerState(t, pool, theirs); state != ContainerStopped {
		t.Errorf("the connected account's stale container is %s, want stopped", state)
	}
	var theirMessage string
	if err := pool.QueryRow(t.Context(), "select coalesce(exit_message, '') from containers where id = $1", theirs).Scan(&theirMessage); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(theirMessage, compute.WaitQuota.Message()) {
		t.Errorf("the connected account's quota wait ended with %q, want its quota wait", theirMessage)
	}
	if state := containerState(t, pool, spare); state != ContainerStopped {
		t.Errorf("the served release's stale container is %s, want stopped", state)
	}
	var servedStatus string
	if err := pool.QueryRow(t.Context(), "select status from tasks where release_id = $1", served.release).Scan(&servedStatus); err != nil {
		t.Fatal(err)
	}
	if servedStatus != string(TaskQueued) {
		t.Errorf("the served release's task is %s, want queued for its running container", servedStatus)
	}
	var status, kind string
	if err := pool.QueryRow(t.Context(), "select status, coalesce(failure ->> 'kind', '') from tasks where release_id = $1", f.release).
		Scan(&status, &kind); err != nil {
		t.Fatal(err)
	}
	if status != string(TaskFailed) || kind != string(FailureStartFailed) {
		t.Fatalf("queued task %s (%s), want failed as start_failed", status, kind)
	}
	for _, c := range []uuid.UUID{young, coming, limited, pinned} {
		if state := containerState(t, pool, c); state != ContainerPending {
			t.Errorf("container %s is %s, want pending", c, state)
		}
	}
}

// A preempted task retries without spending its attempts, so the user's
// retries stay for their own failures. The last preemption the bound allows
// fails it.
func TestPreemptionRetriesWithoutSpendingAttemptsUntilItsBound(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	preempt := func(f attemptFixture) {
		t.Helper()
		err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := e.StopHostContainers(t.Context(), tx, f.host, "the host was reclaimed")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	rerun := func(f *attemptFixture) {
		t.Helper()
		var attempt, container uuid.UUID
		err := pool.QueryRow(t.Context(), `
with ctr as (
    insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
    select workspace_id, release_id, (select workload_id from releases where id = release_id), 'ready', $2, 1, 1000, 1 << 28 from tasks where id = $1 returning id
), att as (
    insert into attempts (task_id, number, container_id, state, deadline_at)
    select t.id, t.attempt_count + 1, ctr.id, 'running', now() + interval '1 hour' from tasks t, ctr where t.id = $1
    returning id, number, container_id
)
update tasks t set status = 'running', attempt_count = att.number, current_attempt_id = att.id
from att where t.id = $1 returning att.id, att.container_id`, uuid.UUID(f.task), uuid.UUID(f.host)).Scan(&attempt, &container)
		if err != nil {
			t.Fatal(err)
		}
		f.attempt, f.container = AttemptID(attempt), ContainerID(container)
	}

	once := runningAttempt(t, pool, `{}`, 1)
	for n := 1; n < MaxPreemptions; n++ {
		preempt(once)
		var status string
		var maxAttempts, preemptions int
		if err := pool.QueryRow(t.Context(), "select status, max_attempts, preemptions from tasks where id = $1", uuid.UUID(once.task)).
			Scan(&status, &maxAttempts, &preemptions); err != nil {
			t.Fatal(err)
		}
		if status != string(TaskQueued) || maxAttempts != 1+n || preemptions != n {
			t.Fatalf("preemption %d: task %s with %d attempts, %d preemptions; want queued with %d and %d", n, status, maxAttempts, preemptions, 1+n, n)
		}
		rerun(&once)
	}
	preempt(once)
	var state, kind string
	var preemptions int
	if err := pool.QueryRow(t.Context(), "select status, failure->>'kind', preemptions from tasks where id = $1", uuid.UUID(once.task)).
		Scan(&state, &kind, &preemptions); err != nil {
		t.Fatal(err)
	}
	if state != string(TaskFailed) || kind != string(FailurePreempted) || preemptions != MaxPreemptions {
		t.Fatalf("at the bound: task %s after %d preemptions, %s; want failed as preempted after %d",
			state, preemptions, kind, MaxPreemptions)
	}

	retried := runningAttempt(t, pool, `{"retry_policy": {"max_attempts": 2}}`, 2)
	preempt(retried)
	rerun(&retried)
	userError := &Failure{Kind: FailureUserError, Type: "ValueError", Message: "bad"}
	finish(t, e, retried, AttemptFailed, userError)
	if s := status(t, pool, retried.task); s != TaskQueued {
		t.Fatalf("user error after a preemption: task %s, want queued for the user's retry", s)
	}
}
