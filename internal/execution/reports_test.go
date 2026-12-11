package execution

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestReportsDriveContainerLifecycle(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerStarting, 1)
	other, _ := placedContainer(t, pool, f, ContainerStarting, 1)

	actions, err := e.ApplyReport(t.Context(), other, ContainerReport{Container: container, Phase: ReportReady})
	if err != nil || len(actions.Stop) != 1 || containerState(t, pool, uuid.UUID(container)) != ContainerStarting {
		t.Fatalf("foreign ready report: %+v, %v", actions, err)
	}
	failedHost, failed := placedContainer(t, pool, f, ContainerStarting, 1)
	if err := e.StartFailed(t.Context(), other, failed, "secret not found: X"); !errors.Is(err, ErrNotAssigned) {
		t.Fatalf("a start failure from a foreign host = %v", err)
	}
	if err := e.StartFailed(t.Context(), failedHost, failed, "secret not found: X"); err != nil {
		t.Fatal(err)
	}
	var state, reason, message string
	if err := pool.QueryRow(t.Context(), "select state, stop_reason, exit_message from containers where id = $1", uuid.UUID(failed)).
		Scan(&state, &reason, &message); err != nil {
		t.Fatal(err)
	}
	if state != string(ContainerStopped) || reason != string(StopStartFailed) || message != "secret not found: X" {
		t.Fatalf("container whose start failed: %s %s %q", state, reason, message)
	}
	if _, err := pool.Exec(t.Context(), "update releases set start_failures = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyReport(t.Context(), host, ContainerReport{Container: container, Phase: ReportReady}); err != nil {
		t.Fatal(err)
	}
	var failures int
	if err := pool.QueryRow(t.Context(), "select start_failures from releases").Scan(&failures); err != nil {
		t.Fatal(err)
	}
	if containerState(t, pool, uuid.UUID(container)) != ContainerReady || failures != 0 {
		t.Fatalf("ready report: state %s, start failures %d", containerState(t, pool, uuid.UUID(container)), failures)
	}

	tasks := submit(t, e, f, 2)
	trace := "Traceback (most recent call last):\n  File \"app.py\", line 3, in <module>\nImportError: no module named reports\n"
	loadError := &Failure{Kind: FailureLoadError, Type: "ImportError", Message: "no module named reports", Traceback: trace}
	if _, err := e.ApplyReport(t.Context(), host, ContainerReport{
		Container: container, Phase: ReportExited,
		Exit: &ContainerExit{Reason: StopLoadError, Message: "import failed", LoadError: loadError},
	}); err != nil {
		t.Fatal(err)
	}
	if containerState(t, pool, uuid.UUID(container)) != ContainerStopped || status(t, pool, tasks[0].ID) != TaskFailed {
		t.Fatal("a load error must stop the container and fail queued tasks")
	}
	output := dbtest.One[string](t, pool,
		"select coalesce(string_agg(data, '' order by id), '') from container_logs where container_id = $1 and stream = 'stderr'", uuid.UUID(container))
	if output != trace {
		t.Fatalf("output of a container that failed to load %q; want the load error's traceback", output)
	}
	actions, err = e.ApplyReport(t.Context(), host, ContainerReport{Container: container, Phase: ReportReady})
	if err != nil || len(actions.Stop) != 1 || actions.Stop[0] != container {
		t.Fatalf("report of stopped container: %+v, %v", actions, err)
	}
}

func TestReconcileStopsMissingAndUnknownContainers(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10, "retry_policy": {"max_attempts": 2}}`)
	tasks := submit(t, e, f, 1)
	host, missing := placedContainer(t, pool, f, ContainerReady, 1)
	claimed, err := e.ClaimTasks(t.Context(), l, host, missing, 1, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatal(err)
	}
	onHost := func(state ContainerState) ContainerID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
values ($1, $2, (select workload_id from releases where id = $2), $4, $3, 1, 1000, 1 << 28) returning id`,
			uuid.UUID(f.workspace), f.release, uuid.UUID(host), string(state)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return ContainerID(id)
	}
	starting, adopted, exited := onHost(ContainerStarting), onHost(ContainerReady), onHost(ContainerReady)
	unknown := ContainerID(uuid.New())
	staleAttempt := AttemptID(uuid.New())

	for range 2 {
		actions, err := e.ReconcileHost(t.Context(), host, []ContainerReport{
			{Container: unknown, Phase: ReportReady, Running: []AttemptID{staleAttempt}},
			{Container: adopted, Phase: ReportStarting},
			{Container: exited, Phase: ReportExited, Exit: &ContainerExit{Reason: StopOutOfMemory}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(actions.Stop) != 1 || actions.Stop[0] != unknown {
			t.Fatalf("stop %v, want only the unknown container", actions.Stop)
		}
	}
	if containerState(t, pool, uuid.UUID(missing)) != ContainerStopped {
		t.Fatal("a ready container the host no longer runs must stop")
	}
	if containerState(t, pool, uuid.UUID(adopted)) != ContainerReady || containerState(t, pool, uuid.UUID(exited)) != ContainerStopped {
		t.Fatalf("after an agent restart the adopted container is %s and the exited one %s; want ready and stopped",
			containerState(t, pool, uuid.UUID(adopted)), containerState(t, pool, uuid.UUID(exited)))
	}
	if status(t, pool, tasks[0].ID) != TaskQueued {
		t.Fatalf("task %s, want queued for retry", status(t, pool, tasks[0].ID))
	}
	commands, err := e.HostCommands(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands.Start) != 1 || commands.Start[0].Container != starting {
		t.Fatalf("start commands %+v, want the unreported starting container", commands.Start)
	}
}

// A ready report lists every attempt the container's slots run. Running
// attempts it omits that started before it are lost and retried; an adopted
// container's starting report and attempts claimed after the report keep
// running.
func TestReadyReportLosesOmittedAttempts(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10, "retry_policy": {"max_attempts": 2}}`)
	submit(t, e, f, 2)
	host, container := placedContainer(t, pool, f, ContainerReady, 2)
	beforeClaim := time.Now().Add(-time.Second)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 2, 0)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claimed %d: %v", len(claimed), err)
	}
	kept, omitted := claimed[0], claimed[1]

	for _, report := range []ContainerReport{
		{Container: container, Phase: ReportStarting, ObservedAt: time.Now()},
		{Container: container, Phase: ReportReady, ObservedAt: beforeClaim},
	} {
		if _, err := e.ReconcileHost(t.Context(), host, []ContainerReport{report}); err != nil {
			t.Fatal(err)
		}
		if status(t, pool, kept.Task) != TaskRunning || status(t, pool, omitted.Task) != TaskRunning {
			t.Fatalf("after a %s report observed at %v the tasks must keep running", report.Phase, report.ObservedAt)
		}
	}

	if _, err := e.ApplyReport(t.Context(), host, ContainerReport{
		Container: container, Phase: ReportReady, Running: []AttemptID{kept.Attempt}, ObservedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if status(t, pool, omitted.Task) != TaskRunning {
		t.Fatal("an attempt claimed moments before the report must keep running")
	}
	if _, err := e.ApplyReport(t.Context(), host, ContainerReport{
		Container: container, Phase: ReportReady, Running: []AttemptID{kept.Attempt}, ObservedAt: time.Now().Add(2 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	var attemptState string
	if err := pool.QueryRow(t.Context(), "select state from attempts where id = $1", uuid.UUID(omitted.Attempt)).Scan(&attemptState); err != nil {
		t.Fatal(err)
	}
	if attemptState != string(AttemptLost) || status(t, pool, omitted.Task) != TaskQueued {
		t.Fatalf("omitted attempt %s, task %s; want lost and queued for a retry", attemptState, status(t, pool, omitted.Task))
	}
	if status(t, pool, kept.Task) != TaskRunning {
		t.Fatal("the reported attempt must keep running")
	}
}
