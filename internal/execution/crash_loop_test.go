package execution

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func startOnHost(t *testing.T, e *Execution, f releaseFixture, host uuid.UUID) []ContainerID {
	t.Helper()
	return database.IDs[ContainerID](dbtest.One[[]uuid.UUID](t, e.pool, `
with started as (
    update containers c set state = 'starting', host_id = $2, assigned_at = now()
    from releases r where r.id = c.release_id and r.workload_id = $1 and c.state = 'pending' returning c.id
) select coalesce(array_agg(id), '{}') from started`, f.workload, host))
}

func exited(t *testing.T, e *Execution, host uuid.UUID, container ContainerID, exit ContainerExit) {
	t.Helper()
	if _, err := e.ApplyReport(t.Context(), compute.HostID(host), ContainerReport{Container: container, Phase: ReportExited, Exit: &exit}); err != nil {
		t.Fatal(err)
	}
}

func planPods(t *testing.T, e *Execution) PlanResult {
	t.Helper()
	result, err := e.PlanPods(t.Context(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A container that exits before it was ever ready failed to start, whatever
// ended it, and counts toward the limit; at the limit queued tasks fail and
// the release keeps no warm minimum. A stop by request or an exit after
// ready does not count.
func TestExitsBeforeReadyCountAsStartFailures(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"resources": {"cpu_millis": 500, "memory_mib": 256}, "max_pending_tasks": 10,
 "autoscaler": {"min_containers": 1, "max_containers": 1}}`)
	failures := func() int {
		t.Helper()
		return dbtest.One[int](t, pool, "select start_failures from releases where id = $1", f.release)
	}
	task := submit(t, e, f, 1)[0]

	host, ready := placedContainer(t, pool, f, ContainerReady, 1)
	exited(t, e, uuid.UUID(host), ready, ContainerExit{Reason: StopCrashed})
	host, stopped := placedContainer(t, pool, f, ContainerStarting, 1)
	exited(t, e, uuid.UUID(host), stopped, ContainerExit{Reason: StopRequested})
	if n := failures(); n != 0 {
		t.Fatalf("a crash after ready and a requested stop counted %d start failures", n)
	}

	code := 3
	for n, exit := range []ContainerExit{
		{Reason: StopCrashed, Message: "exit code 3: seed the devbox root: no space left on device"},
		{Reason: StopExited, ExitCode: &code},
		{Reason: StopOutOfMemory},
	} {
		host, container := placedContainer(t, pool, f, ContainerStarting, 1)
		exited(t, e, uuid.UUID(host), container, exit)
		if got := failures(); got != n+1 {
			t.Fatalf("after a %s exit before ready, start failures = %d, want %d", exit.Reason, got, n+1)
		}
	}
	if kind := failureKind(t, pool, task.ID); status(t, pool, task.ID) != TaskFailed || kind != FailureStartFailed {
		t.Fatalf("at the limit the queued task is %s (%q), want failed as start_failed", status(t, pool, task.ID), kind)
	}
	dbtest.Exec(t, pool, "update containers set stopped_at = now() - interval '1 hour'")
	if created := plan(t, e).Created; created != 0 {
		t.Fatalf("a release at the start failure limit started %d containers", created)
	}
}

func TestAPodWhoseCommandEndsAtOnceStopsRestarting(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "devbox", 600)
	host := newHost(t, pool)
	ends := func(ran time.Duration) (failures int) {
		t.Helper()
		dbtest.Exec(t, pool, "update containers set stopped_at = now() - interval '1 hour' where state = 'stopped'")
		planPods(t, e)
		started := startOnHost(t, e, f, host)
		if len(started) != 1 {
			t.Fatalf("planning started %d containers, want 1", len(started))
		}
		if _, err := e.ApplyReport(t.Context(), compute.HostID(host), ContainerReport{Container: started[0], Phase: ReportReady}); err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, pool, "update containers set ready_at = now() - make_interval(secs => $2) where id = $1", uuid.UUID(started[0]), ran.Seconds())
		exited(t, e, host, started[0], ContainerExit{Reason: StopExited, ExitCode: new(9), Message: "exit code 9"})
		return dbtest.One[int](t, pool, "select start_failures from releases where id = $1", f.release)
	}
	if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		ran  time.Duration
		want int
	}{{0, 1}, {podStartedAfter, 0}, {0, 1}, {0, 2}, {0, StartFailureLimit}} {
		if got := ends(step.ran); got != step.want {
			t.Fatalf("a command that ran for %s left %d failed starts, want %d", step.ran, got, step.want)
		}
	}
	if reason, err := e.PodStartFailure(t.Context(), f.workload, time.Now().Add(-time.Minute)); err != nil || !strings.Contains(reason, "exit code 9") {
		t.Fatalf("a caller waiting for the pod is told %q, %v; want how its command ended", reason, err)
	}
	dbtest.Exec(t, pool, "update containers set stopped_at = now() - interval '1 hour'")
	if created := planPods(t, e).Created; created != 0 {
		t.Fatalf("a pod past the start failure limit started %d containers", created)
	}
}

// After a failed start the next container waits, longer after each
// consecutive failure, and the plan names when it may start.
func TestFailedStartsBackOff(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "pod", 600)
	host := newHost(t, pool)
	if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}

	for n, delay := range []time.Duration{startBackoffBase, 2 * startBackoffBase} {
		if created := planPods(t, e).Created; created != 1 {
			t.Fatalf("attempt %d: planning started %d containers, want 1", n+1, created)
		}
		for _, c := range startOnHost(t, e, f, host) {
			exited(t, e, host, c, ContainerExit{Reason: StopCrashed, Message: "exit code 3"})
		}
		result := planPods(t, e)
		stopped := dbtest.One[time.Time](t, pool, "select max(stopped_at) from containers where release_id = $1", f.release)
		if result.Created != 0 || !result.RetryAt.Equal(stopped.Add(delay)) {
			t.Fatalf("after failure %d: started %d, retry at %s; want none until %s after the stop at %s",
				n+1, result.Created, result.RetryAt, delay, stopped)
		}
		dbtest.Exec(t, pool, "update containers set stopped_at = stopped_at - make_interval(secs => $1)", delay.Seconds())
	}

	fn := deployedFunction(t, pool, `{}`)
	queueTasks(t, pool, fn, 1, 0)
	container := readyContainer(t, pool, fn, host, 0)
	dbtest.Exec(t, pool, "update containers set state = 'starting', ready_at = null where id = $1", container)
	exited(t, e, host, ContainerID(container), ContainerExit{Reason: StopCrashed})
	if result := plan(t, e); result.Created != 0 || result.RetryAt.IsZero() {
		t.Fatalf("a function retried a failed start at once: %+v", result)
	}
}

// A user action on a release that stopped at the start failure limit, a
// submitted task or a pod wake, gives it one fresh start at once. When that
// start fails the action's work fails with its error, and an action within
// the backoff after it is held on that error without another start.
func TestATaskRetriesAReleaseThatStoppedStarting(t *testing.T) {
	t.Parallel()
	t.Run("task", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		l := listen(t, pool)
		f := deployedFunction(t, pool, `{"resources": {"cpu_millis": 500, "memory_mib": 256}, "max_pending_tasks": 10}`)
		host := newHost(t, pool)
		_, failed := placedContainer(t, pool, f, ContainerStopped, 1)
		dbtest.Exec(t, pool, `update containers set stop_reason = 'start_failed', exit_message = 'pull image: not found',
stopped_at = now() - interval '1 hour' where id = $1`, uuid.UUID(failed))
		dbtest.Exec(t, pool, "update releases set start_failures = $2 where id = $1", f.release, StartFailureLimit)

		first := submit(t, e, f, 1)[0]
		if first.Status != TaskQueued {
			t.Fatalf("a task for a release past its backoff is %s, want queued", first.Status)
		}
		if created := plan(t, e).Created; created != 1 {
			t.Fatalf("the retried release started %d containers, want 1 at once", created)
		}
		dbtest.Exec(t, pool, "update containers set state = 'starting', host_id = $2, assigned_at = now() where release_id = $1 and state = 'pending'", f.release, host)
		fresh := dbtest.One[uuid.UUID](t, pool, "select id from containers where release_id = $1 and state = 'starting'", f.release)
		const cause = "exit code 1: secret DATABASE_URL is not set"
		exited(t, e, host, ContainerID(fresh), ContainerExit{Reason: StopCrashed, Message: cause})
		task, err := e.GetTask(t.Context(), l, f.workspace, first.ID, 0)
		if err != nil || task.Status != TaskFailed || task.Failure == nil || task.Failure.Kind != FailureStartFailed || task.Failure.Message != cause {
			t.Fatalf("the task whose fresh start failed: %+v, %v", task.Failure, err)
		}

		second := submit(t, e, f, 1)[0]
		if second.Status != TaskFailed || second.Failure == nil || second.Failure.Message != cause {
			t.Fatalf("a task within the backoff: %s %+v, want failed with %q", second.Status, second.Failure, cause)
		}
		if created := plan(t, e).Created; created != 0 {
			t.Fatalf("a task within the backoff started %d containers", created)
		}
	})
	t.Run("pod wake", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		f := deployedPod(t, pool, "devbox", 600)
		wake := func() (*Failure, int) {
			t.Helper()
			retry, err := e.WakePod(t.Context(), f.workspace, f.workload)
			if err != nil {
				t.Fatal(err)
			}
			planPods(t, e)
			return retry, containerStates(t, pool, f.release)[ContainerPending]
		}
		const reason = "the root disk of 10 GiB is too small for its image of 11 GiB; make the root disk at least 13 GiB"
		failAll := func(ago time.Duration, failures int) {
			t.Helper()
			dbtest.Exec(t, pool, `
with failed as (
    update containers set state = 'stopped', stop_reason = 'start_failed', stopped_at = now() - make_interval(secs => $3),
           exit_message = $4
    where release_id = $1 and state <> 'stopped'
)
update releases set start_failures = $2 where id = $1`, f.release, failures, ago.Seconds(), reason)
		}
		if _, n := wake(); n != 1 {
			t.Fatalf("a woken pod has %d pending containers", n)
		}
		failAll(time.Hour, StartFailureLimit)
		dbtest.Exec(t, pool, "update pod_states set woken_at = now() - interval '1 hour'")
		view, err := e.PodView(t.Context(), f.workspace, f.workload, notSaving)
		if err != nil || view.Phase != apitypes.DevboxPhaseFailed || !strings.Contains(view.Reason, reason) || view.Failed == nil {
			t.Fatalf("view of a release past the start failure limit = %+v, %v", view, err)
		}
		if held, n := wake(); held != nil || n != 1 {
			t.Fatalf("a wake of a stopped release: held on %+v with %d pending, want one fresh start", held, n)
		}
		failAll(0, StartFailureLimit)
		if held, n := wake(); held == nil || held.Message != reason || n != 0 {
			t.Fatalf("a wake right after the fresh start failed: held on %+v with %d pending, want held", held, n)
		}

		failAll(0, 1)
		for range 3 {
			if held, n := wake(); held != nil || n != 0 {
				t.Fatalf("a wake during the backoff: held on %+v with %d pending", held, n)
			}
		}
	})
}
