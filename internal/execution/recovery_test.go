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
	timedOut := dbtest.One[int](t, pool, "select count(*) from attempts where state = 'timed_out'")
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
// limit and one pinned to a joined machine keep waiting. A release with a
// container on a host keeps its queued work when a stale pending one stops.
func TestPendingWorkFailsAfterTheQueueTimeout(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	timeout := compute.DefaultPolicy().QueueTimeout
	pending := func(f releaseFixture, age time.Duration, wait compute.CapacityWait, host *uuid.UUID) uuid.UUID {
		t.Helper()
		return dbtest.One[uuid.UUID](t, pool, `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at, capacity_wait, capacity_host_id)
values ($1, $2, $3, 'pending', 1, 1000, 1 << 29, now() - make_interval(secs => $4), nullif($5, ''), $6) returning id`,
			f.workspace, f.release, f.workload, age.Seconds(), string(wait), host)
	}
	starting := func(age time.Duration) uuid.UUID {
		t.Helper()
		id := readyContainer(t, pool, deployedFunction(t, pool, `{}`), newHost(t, pool), age)
		dbtest.Exec(t, pool, "update containers set state = 'starting', ready_at = null where id = $1", id)
		return id
	}
	unserved, served, connected := deployedFunction(t, pool, `{}`), deployedFunction(t, pool, `{}`), deployedFunction(t, pool, `{}`)
	queueTasks(t, pool, unserved, 1, 0)
	queueTasks(t, pool, served, 1, 0)
	launched := newHost(t, pool)
	dbtest.Exec(t, pool, "update hosts set provider = 'aws', phase = 'booting' where id = $1", launched)
	readyContainer(t, pool, served, launched, 0)
	dbtest.Exec(t, pool, `
with u as (insert into users (email) values ('c-' || gen_random_uuid() || '@example.com') returning id),
     conn as (insert into cloud_connections (account_id, aws_account_id, phase) select id, '111122223333', 'ready' from u returning id)
update workspaces set connection_id = conn.id from conn where workspaces.id = $1`, connected.workspace)
	past := timeout + time.Minute
	cases := []struct {
		name      string
		container uuid.UUID
		want      ContainerState
		message   string
	}{
		{"past the timeout", pending(unserved, past, compute.WaitCooldown, nil), ContainerStopped, "no machine"},
		{"past the timeout beside a running one", pending(served, past, compute.WaitCooldown, nil), ContainerStopped, "no machine"},
		{"past the timeout in a connected account", pending(connected, past, compute.WaitQuota, nil), ContainerStopped, "AWS Service Quotas"},
		{"past the timeout with a snapshot of a processor no type has", pending(unserved, past, compute.WaitProcessor, nil), ContainerStopped, "processor"},
		{"within the timeout", pending(unserved, timeout-time.Minute, compute.WaitCooldown, nil), ContainerPending, ""},
		{"with its host on the way", pending(unserved, past, compute.WaitProvisioning, &launched), ContainerPending, ""},
		{"held by the fleet's host limit", pending(unserved, past, compute.WaitLimit, nil), ContainerPending, ""},
		{
			"pinned to a joined machine", pending(deployedFunction(t, pool, `{"placement": {"machine": "studio"}}`), past, compute.WaitCooldown, nil),
			ContainerPending, "",
		},
		{"starting past the start timeout", starting(StartTimeout + time.Minute), ContainerStopped, ""},
		{"starting within the start timeout", starting(StartTimeout - time.Minute), ContainerStarting, ""},
	}

	timeOutStarts(t, e)
	for _, c := range cases {
		var state, reason, message string
		if err := pool.QueryRow(t.Context(), "select state, coalesce(stop_reason, ''), coalesce(exit_message, '') from containers where id = $1", c.container).
			Scan(&state, &reason, &message); err != nil {
			t.Fatal(err)
		}
		if ContainerState(state) != c.want || (reason == string(StopStartFailed)) != (c.want == ContainerStopped) || !strings.Contains(message, c.message) {
			t.Errorf("a container %s is %s (%s) with %q; want %s with %q", c.name, state, reason, message, c.want, c.message)
		}
	}
	for release, want := range map[uuid.UUID]string{unserved.release: "failed start_failed", served.release: "queued "} {
		if got := dbtest.One[string](t, pool, "select status || ' ' || coalesce(failure ->> 'kind', '') from tasks where release_id = $1", release); got != want {
			t.Errorf("the queued task of a release whose container timed out is %q, want %q", got, want)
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
