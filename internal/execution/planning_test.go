package execution

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func newVersion(t *testing.T, pool *pgxpool.Pool, f releaseFixture, spec string) releaseFixture {
	t.Helper()
	next := f
	err := pool.QueryRow(t.Context(), `
insert into releases (workload_id, version, spec, spec_digest, source_sha256)
select $1, 2, '{"resources": {"cpu_millis": 1000, "memory_mib": 512}}'::jsonb || $2::jsonb, sha256('spec2'), sha256('src')
returning id`, f.workload, spec).Scan(&next.release)
	if err != nil {
		t.Fatalf("insert release: %v", err)
	}
	return next
}

func queueTasks(t *testing.T, pool *pgxpool.Pool, f releaseFixture, n int, delay time.Duration) {
	t.Helper()
	dbtest.Exec(t, pool, `
insert into tasks (workspace_id, workload_id, release_id, status, max_attempts, available_at)
select $1, $2, $3, 'queued', 1, now() + make_interval(secs => $5)
from generate_series(1, $4)`, f.workspace, f.workload, f.release, n, delay.Seconds())
}

func readyContainer(t *testing.T, pool *pgxpool.Pool, f releaseFixture, host uuid.UUID, readyFor time.Duration) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1 << 29, now() - make_interval(secs => $4), now() - make_interval(secs => $4))
returning id`, f.workspace, f.release, host, readyFor.Seconds()).Scan(&id)
	if err != nil {
		t.Fatalf("insert container: %v", err)
	}
	return id
}

func attemptOn(t *testing.T, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, f releaseFixture, container uuid.UUID, finishedAgo time.Duration,
) uuid.UUID {
	t.Helper()
	status, state := "running", "running"
	var finished *time.Duration
	if finishedAgo > 0 {
		status, state, finished = "succeeded", "succeeded", &finishedAgo
	}
	var finishedSecs *float64
	if finished != nil {
		s := finished.Seconds()
		finishedSecs = &s
	}
	var attempt, task uuid.UUID
	err := db.QueryRow(t.Context(), `
with task as (
    insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, started_at)
    values ($1, $2, $3, $5, 1, 1, now()) returning id
)
insert into attempts (task_id, number, container_id, state, deadline_at, finished_at)
select task.id, 1, $4, $6, now() + interval '1 hour', now() - make_interval(secs => $7::float8) from task
returning id, task_id`,
		f.workspace, f.workload, f.release, container, status, state, finishedSecs).Scan(&attempt, &task)
	if err != nil {
		t.Fatalf("insert attempt: %v", err)
	}
	var updated uuid.UUID
	if err := db.QueryRow(t.Context(), "update tasks set current_attempt_id = $1 where id = $2 returning id", attempt, task).Scan(&updated); err != nil {
		t.Fatalf("link attempt: %v", err)
	}
	return attempt
}

func runningOn(t *testing.T, pool *pgxpool.Pool, f releaseFixture, container ContainerID, maxAttempts int) (TaskID, AttemptID) {
	t.Helper()
	attempt := attemptOn(t, pool, f, uuid.UUID(container), 0)
	var task uuid.UUID
	if err := pool.QueryRow(t.Context(), "update tasks t set max_attempts = $2 from attempts a where a.id = $1 and t.id = a.task_id returning t.id",
		attempt, maxAttempts).Scan(&task); err != nil {
		t.Fatal(err)
	}
	return TaskID(task), AttemptID(attempt)
}

func containerStates(t *testing.T, pool *pgxpool.Pool, release uuid.UUID) map[ContainerState]int {
	t.Helper()
	rows, err := pool.Query(t.Context(), "select state, count(*) from containers where release_id = $1 group by state", release)
	if err != nil {
		t.Fatal(err)
	}
	states := map[ContainerState]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			t.Fatal(err)
		}
		states[ContainerState(state)] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return states
}

func containerState(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) ContainerState {
	t.Helper()
	var state string
	if err := pool.QueryRow(t.Context(), "select state from containers where id = $1", id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return ContainerState(state)
}

func plan(t *testing.T, e *Execution) PlanResult {
	t.Helper()
	result, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return result
}

func TestPlanScalesWithDemandWithinLimits(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"concurrency": 2, "autoscaler": {"tasks_per_container": 4, "max_containers": 3}}`)

	queueTasks(t, pool, f, 5, 0)
	queueTasks(t, pool, f, 20, time.Hour)
	plan(t, e)
	if got := containerStates(t, pool, f.release)[ContainerPending]; got != 2 {
		t.Fatalf("5 available tasks at 4 per container: %d pending, want 2", got)
	}
	var slots, cpu, memory int64
	if err := pool.QueryRow(t.Context(), "select slots, cpu_millis, memory_bytes from containers where release_id = $1 limit 1", f.release).Scan(&slots, &cpu, &memory); err != nil {
		t.Fatal(err)
	}
	if slots != 2 || cpu != 1000 || memory != 512<<20 {
		t.Fatalf("container slots %d cpu %d memory %d; want the spec's concurrency and resources", slots, cpu, memory)
	}

	queueTasks(t, pool, f, 50, 0)
	plan(t, e)
	if got := containerStates(t, pool, f.release)[ContainerPending]; got != 3 {
		t.Fatalf("demand above the maximum: %d pending, want max_containers 3", got)
	}

	dbtest.Exec(t, pool, "update tasks set status = 'cancelled', finished_at = now() where release_id = $1", f.release)
	plan(t, e)
	var stopped int
	if err := pool.QueryRow(t.Context(), "select count(*) from containers where release_id = $1 and state = 'stopped' and stop_reason = 'stopped'", f.release).Scan(&stopped); err != nil {
		t.Fatal(err)
	}
	if stopped != 3 {
		t.Fatalf("%d pending containers stopped after demand ended, want 3", stopped)
	}

	minimum := `{"autoscaler": {"min_containers": 2, "max_containers": 5}}`
	active := deployedFunction(t, pool, minimum)
	inactive := newVersion(t, pool, active, minimum)
	queueTasks(t, pool, inactive, 1, 0)
	plan(t, e)
	if got := containerStates(t, pool, active.release)[ContainerPending]; got != 2 {
		t.Fatalf("active release without demand: %d pending, want min_containers 2", got)
	}
	if got := containerStates(t, pool, inactive.release)[ContainerPending]; got != 1 {
		t.Fatalf("inactive release with one task: %d pending, want 1 (no minimum)", got)
	}
}

// TestContainersReserveMemoryForTheirMounters: a container's memory, which
// placement and billing read, is its spec's plus one mounter's share for its
// platform volumes and one per distinct cloud bucket; its start tells the
// host that share.
func TestContainersReserveMemoryForTheirMounters(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	bucket := func(name, bucket, prefix string) string {
		return `{"name": "` + name + `", "cloud_bucket": {"bucket": "` + bucket + `", "prefix": "` + prefix +
			`", "access_key_secret": "K", "secret_key_secret": "S"}}`
	}
	f := deployedFunction(t, pool, `{"volumes": [{"name": "a"}, {"name": "b"}, `+
		bucket("m1", "models", "x/")+`, `+bucket("m2", "models", "y/")+`, `+bucket("o", "other", "")+`]}`)
	queueTasks(t, pool, f, 1, 0)
	plan(t, e)
	host := newHost(t, pool)
	var memory int64
	if err := pool.QueryRow(t.Context(), `
update containers set state = 'starting', host_id = $2, assigned_at = now() where release_id = $1
returning memory_bytes`, f.release, host).Scan(&memory); err != nil {
		t.Fatal(err)
	}
	reserve := int64(3 * hostproto.MounterMemoryBytes)
	if memory != 512<<20+reserve {
		t.Fatalf("container memory %d MiB, want the spec's 512 MiB and three mounters'", memory>>20)
	}
	commands, err := e.HostCommands(t.Context(), compute.HostID(host))
	if err != nil {
		t.Fatal(err)
	}
	if len(commands.Start) != 1 || commands.Start[0].MountReserveBytes != reserve || commands.Start[0].MemoryBytes != memory {
		t.Fatalf("start commands %+v, want one reserving %d of its %d bytes for mounters", commands.Start, reserve, memory)
	}
}

// Two planners racing on one release never create more than max_containers:
// the planning lock lets one decide while the other skips.
func TestConcurrentPlannersRespectMaxContainers(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"autoscaler": {"max_containers": 5}}`)
	queueTasks(t, pool, f, 100, 0)

	for round := range 20 {
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for range 4 {
			wg.Go(func() {
				if _, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
					errs <- err
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := containerStates(t, pool, f.release)[ContainerPending]; got != 5 {
			t.Fatalf("round %d: %d live containers, want max_containers 5", round, got)
		}
		dbtest.Exec(t, pool, "update containers set state = 'stopped', stopped_at = now() where release_id = $1", f.release)
	}
}

func TestIdleDrainRespectsKeepWarmAndRunningAttempts(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"keep_warm_seconds": 60, "autoscaler": {"max_containers": 5}}`)
	host := newHost(t, pool)
	idle := readyContainer(t, pool, f, host, 5*time.Minute)
	recent := readyContainer(t, pool, f, host, 5*time.Minute)
	attemptOn(t, pool, f, recent, 10*time.Second)
	justReady := readyContainer(t, pool, f, host, 10*time.Second)
	busy := readyContainer(t, pool, f, host, 5*time.Minute)
	attemptOn(t, pool, f, busy, 0)

	next := dbtest.Listen(t, pool, database.ChannelHost)

	plan(t, e)
	if state := containerState(t, pool, idle); state != ContainerDraining {
		t.Fatalf("idle container is %s; want the container idle past keep_warm_seconds draining", state)
	}
	for _, id := range []uuid.UUID{recent, justReady, busy} {
		if state := containerState(t, pool, id); state != ContainerReady {
			t.Fatalf("container %s is %s, want ready", id, state)
		}
	}
	if n := next(); n.Payload != host.String() {
		t.Fatalf("host wake: %v; want lc_host for the drained container's host", n)
	}
}

// A claim holding the container FOR SHARE with its attempt not yet committed
// must not lose the container to a drain: the planner skips it without
// blocking, and afterwards sees the running attempt.
func TestDrainSkipsAContainerBeingClaimed(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"keep_warm_seconds": 0, "autoscaler": {"max_containers": 5}}`)
	host := newHost(t, pool)
	container := readyContainer(t, pool, f, host, time.Minute)

	claim, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = claim.Rollback(context.WithoutCancel(t.Context())) }()
	var locked uuid.UUID
	if err := claim.QueryRow(t.Context(), "select id from containers where id = $1 and state = 'ready' for share", container).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	attemptOn(t, claim, f, container, 0)

	planned := make(chan PlanResult, 1)
	go func() {
		result, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Error(err)
		}
		planned <- result
	}()
	select {
	case <-planned:
		if state := containerState(t, pool, container); state != ContainerReady {
			t.Fatalf("planner drained a container a claim holds: %s", state)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("planner blocked on a claimed container")
	}
	if err := claim.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, pool, "update releases set spec = jsonb_set(spec, '{autoscaler,tasks_per_container}', '100') where id = $1", f.release)
	readyContainer(t, pool, f, host, time.Minute)
	plan(t, e)
	if state := containerState(t, pool, container); state != ContainerReady {
		t.Fatalf("claimed container is %s after the claim committed, want ready", state)
	}
}

func TestStoppedWorkloadOrPausedAppWindsDown(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		stop    string
		running AttemptState
	}{
		"stopped workload": {"update workloads set desired_state = 'stopped' where id = $1", AttemptRunning},
		"paused app":       {"update apps set state = 'paused' where id = (select app_id from workloads where id = $1)", AttemptRunning},
		"deleted workload": {"update workloads set desired_state = 'deleted', deleted_at = now() where id = $1", AttemptCancelled},
	} {
		stop := c.stop
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			e := NewExecution(pool)
			f := deployedFunction(t, pool, `{"autoscaler": {"max_containers": 5}}`)
			host := newHost(t, pool)
			busy := readyContainer(t, pool, f, host, time.Minute)
			attempt := attemptOn(t, pool, f, busy, 0)
			queueTasks(t, pool, f, 3, 0)
			plan(t, e)

			dbtest.Exec(t, pool, stop, f.workload)
			plan(t, e)
			states := containerStates(t, pool, f.release)
			if states[ContainerPending] != 0 || states[ContainerDraining] != 1 || states[ContainerReady] != 0 {
				t.Fatalf("%s: containers %v; want pending stopped and the busy one draining", stop, states)
			}
			var queued, cancelled int
			if err := pool.QueryRow(t.Context(), `
select count(*) filter (where status = 'queued'), count(*) filter (where status = 'cancelled')
from tasks where release_id = $1`, f.release).Scan(&queued, &cancelled); err != nil {
				t.Fatal(err)
			}
			wantCancelled, wantCommands := 3, 0
			if c.running == AttemptCancelled {
				wantCancelled, wantCommands = 4, 1
			}
			if queued != 0 || cancelled != wantCancelled {
				t.Fatalf("%s: %d queued, %d cancelled; want %d cancelled and none queued", stop, queued, cancelled, wantCancelled)
			}
			var attemptState string
			if err := pool.QueryRow(t.Context(), "select state from attempts where id = $1", attempt).Scan(&attemptState); err != nil {
				t.Fatal(err)
			}
			if attemptState != string(c.running) {
				t.Fatalf("%s: running attempt became %s, want %s", stop, attemptState, c.running)
			}
			commands, err := e.HostCommands(t.Context(), compute.HostID(host))
			if err != nil || len(commands.Stop) != wantCommands || len(commands.Cancel) != wantCommands {
				t.Fatalf("%s: host commands %+v, %v; want %d stop and slot kill", stop, commands, err, wantCommands)
			}
		})
	}
	t.Run("instances of a paused app", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		f := deployedPod(t, pool, "sandbox", 600)
		running, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release})
		if err != nil {
			t.Fatal(err)
		}
		readyOnHost(t, pool, e, running.ID)
		pending, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release})
		if err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, pool, "update apps set state = 'paused'")
		if err := e.StopIdle(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		if got := containerState(t, pool, uuid.UUID(running.ID)); got != ContainerDraining {
			t.Fatalf("a running instance of a paused app is %s", got)
		}
		if got := containerState(t, pool, uuid.UUID(pending.ID)); got != ContainerStopped {
			t.Fatalf("a pending instance of a paused app is %s", got)
		}
	})
}

func handingBack(t *testing.T, pool *pgxpool.Pool) (onDemand, spot uuid.UUID) {
	t.Helper()
	onDemand, spot = newHost(t, pool), newHost(t, pool)
	dbtest.Exec(t, pool, "update hosts set market = 'on_demand', hands_back_at = now() where id = $1", onDemand)
	return onDemand, spot
}

func replacements(t *testing.T, pool *pgxpool.Pool, old uuid.UUID) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	if err := pool.QueryRow(t.Context(), "select coalesce(array_agg(id), '{}') from containers where replaces = $1 and state <> 'stopped'", old).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

// A ready container whose host hands Spot-tolerant work back serves until
// its replacement is ready, past max_containers of one, then drains, even
// once its host lends again: a function's and an HTTP workload's alike.
func TestALeavingContainerServesUntilItsReplacementIsReady(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind string
		spec string
	}{
		{"function", `{"kind": "function", "autoscaler": {"min_containers": 1}}`},
		{"endpoint", `{"kind": "endpoint", "http": {}, "autoscaler": {"min_containers": 1}}`},
	} {
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			e := NewExecution(pool)
			f := deployedFunction(t, pool, c.spec)
			dbtest.Exec(t, pool, "update workloads set kind = $2 where id = $1", f.workload, c.kind)
			plan := func() {
				t.Helper()
				if _, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
					t.Fatal(err)
				}
				if _, err := e.PlanServing(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
					t.Fatal(err)
				}
			}
			onDemand, spot := handingBack(t, pool)
			old := readyContainer(t, pool, f, onDemand, time.Minute)

			plan()
			next := replacements(t, pool, old)
			if state := containerState(t, pool, old); state != ContainerReady || len(next) != 1 {
				t.Fatalf("leaving container is %s with replacements %v; want ready with one", state, next)
			}
			dbtest.Exec(t, pool, "update hosts set hands_back_at = null where id = $1", onDemand)
			dbtest.Exec(t, pool, "update containers set state = 'ready', host_id = $2, assigned_at = now(), ready_at = now() where id = $1", next[0], spot)
			plan()
			if state := containerState(t, pool, old); state != ContainerDraining {
				t.Fatalf("container with a ready replacement is %s, want draining", state)
			}
		})
	}
	leavingWithoutAReplacement(t)
}

// The other ways a container leaves a host handing work back: a busy one
// drains at once with its attempts still running there and nothing replaces
// it while no other work asks; at the account's container limit it drains so
// its replacement starts once it stops; and work that cannot move, with a
// disk, pinned to a zone or unable to run on Spot, stays unreplaced.
func leavingWithoutAReplacement(t *testing.T) {
	t.Run("busy", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		f := deployedFunction(t, pool, `{"kind": "function", "autoscaler": {"max_containers": 5, "tasks_per_container": 2}}`)
		onDemand, _ := handingBack(t, pool)
		busy := readyContainer(t, pool, f, onDemand, time.Minute)
		attempt := attemptOn(t, pool, f, busy, 0)
		attemptOn(t, pool, f, busy, 0)

		plan(t, e)
		var state string
		if err := pool.QueryRow(t.Context(), "select state from attempts where id = $1", attempt).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if got := containerState(t, pool, busy); got != ContainerDraining || state != string(AttemptRunning) {
			t.Fatalf("busy leaving container is %s with its attempt %s; want draining with it running", got, state)
		}
		if states := containerStates(t, pool, f.release); states[ContainerPending] != 0 {
			t.Fatalf("containers %v; want no replacement", states)
		}
	})
	t.Run("account at its limit", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		f := deployedFunction(t, pool, `{"kind": "function", "autoscaler": {"min_containers": 1}}`)
		unwaive(t, pool, f, billing.NanosPerUSD)
		onDemand, _ := handingBack(t, pool)
		old := readyContainer(t, pool, f, onDemand, time.Minute)
		other := newVersion(t, pool, f, `{"kind": "function"}`)
		dbtest.Exec(t, pool, `insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes)
select $1, $2, (select workload_id from releases where id = $2), 'pending', 1, 1000, 1 << 29 from generate_series(1, $3)`,
			f.workspace, other.release, noCardContainerLimit(t, pool)-1)

		plan(t, e)
		if state := containerState(t, pool, old); state != ContainerDraining || len(replacements(t, pool, old)) != 0 {
			t.Fatalf("leaving container at the account's limit is %s; want draining, unreplaced", state)
		}
		dbtest.Exec(t, pool, "update containers set state = 'stopped', stopped_at = now() where id = $1", old)
		plan(t, e)
		if states := containerStates(t, pool, f.release); states[ContainerPending] != 1 {
			t.Fatalf("containers %v once it stopped; want its replacement pending", states)
		}
	})
	t.Run("cannot move", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		host, _ := handingBack(t, pool)
		var stay []uuid.UUID
		for _, c := range []struct{ spec, class string }{
			{`{"kind": "function", "disks": [{"name": "data", "mount_path": "/data", "size_gib": 1}]}`, "auto"},
			{`{"kind": "function", "placement": {"availability_zone": "us-east-2a"}}`, "pinned"},
			{`{"kind": "function", "placement": {"preemptible": false}}`, "non_preemptible"},
		} {
			f := deployedFunction(t, pool, c.spec)
			id := readyContainer(t, pool, f, host, time.Minute)
			dbtest.Exec(t, pool, "update containers set rate_class = $2 where id = $1", id, c.class)
			attemptOn(t, pool, f, id, 0)
			stay = append(stay, id)
		}
		plan(t, e)
		for _, id := range stay {
			if state := containerState(t, pool, id); state != ContainerReady || len(replacements(t, pool, id)) != 0 {
				t.Errorf("container %s is %s, want ready and unreplaced", id, state)
			}
		}
	})
}

// Claims race the planner on many idle containers. A claim inserts its
// attempt only while it holds a ready container FOR SHARE, so no draining
// container may ever carry a running attempt.
func TestDrainNeverOverlapsConcurrentClaims(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"keep_warm_seconds": 0, "max_pending_tasks": 100, "autoscaler": {"max_containers": 100, "tasks_per_container": 1000}}`)
	host := newHost(t, pool)
	containers := make([]uuid.UUID, 40)
	for i := range containers {
		containers[i] = readyContainer(t, pool, f, host, time.Minute)
	}
	submit(t, e, f, len(containers))

	ctx := t.Context()
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := worker; i < len(containers); i += 8 {
				if _, err := e.ClaimTasks(ctx, l, compute.HostID(host), ContainerID(containers[i]), 1, 0); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			if _, err := e.Plan(ctx, slog.New(slog.DiscardHandler)); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()

	var overlapping int
	if err := pool.QueryRow(ctx, `
select count(*) from containers c
where c.state = 'draining'
  and exists (select 1 from attempts a where a.container_id = c.id and a.state = 'running')`).Scan(&overlapping); err != nil {
		t.Fatal(err)
	}
	if overlapping != 0 {
		t.Fatalf("%d draining containers carry running attempts", overlapping)
	}
}
