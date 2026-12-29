package execution

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func pendingReason(t *testing.T, e *Execution, f releaseFixture, id TaskID) PendingReason {
	t.Helper()
	task, err := e.readTask(t.Context(), f.workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	if task.Pending == nil {
		return ""
	}
	return task.Pending.Reason
}

func TestListTasksPagesNewestFirstWithFilters(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	tasks := submit(t, e, f, 5)
	if _, err := e.CancelTask(t.Context(), f.workspace, tasks[0].ID); err != nil {
		t.Fatal(err)
	}

	var seen []TaskID
	cursor := ""
	for range 3 {
		page, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{}, 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range page.Tasks {
			seen = append(seen, task.ID)
		}
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	if len(seen) != 5 || seen[0] != tasks[4].ID || seen[4] != tasks[0].ID {
		t.Fatalf("paged tasks %v, want all five newest first", seen)
	}

	app := "reports"
	fn := "summarize"
	cancelled := TaskCancelled
	page, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{App: &app, Function: &fn, Status: &cancelled}, 10, "")
	if err != nil || len(page.Tasks) != 1 || page.Tasks[0].ID != tasks[0].ID {
		t.Fatalf("filtered tasks %+v %v, want the cancelled one", page.Tasks, err)
	}
	queued := TaskQueued
	page, err = e.ListTasks(t.Context(), f.workspace, TaskFilter{App: &app, Status: &queued}, 10, "")
	if err != nil || len(page.Tasks) != 4 || page.Tasks[0].Pending == nil {
		t.Fatalf("queued app tasks %d %v, want four with pending progress", len(page.Tasks), err)
	}
	other := "other"
	if page, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{App: &other}, 10, ""); err != nil || len(page.Tasks) != 0 {
		t.Fatalf("unknown app tasks %+v %v", page.Tasks, err)
	}
	if _, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{Function: &fn}, 10, ""); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("function without app error %v", err)
	}
	if _, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{}, 10, "nope"); !errors.Is(err, apitypes.ErrInvalidCursor) {
		t.Fatalf("bad cursor error %v", err)
	}

	one, two := 1, 2
	if page, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{App: &app, Function: &fn, Version: &one}, 10, ""); err != nil || len(page.Tasks) != 5 {
		t.Fatalf("version 1 tasks %d %v, want all five", len(page.Tasks), err)
	}
	if page, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{App: &app, Function: &fn, Version: &two}, 10, ""); err != nil || len(page.Tasks) != 0 {
		t.Fatalf("version 2 tasks %d %v, want none", len(page.Tasks), err)
	}
	if _, err := e.ListTasks(t.Context(), f.workspace, TaskFilter{App: &app, Version: &one}, 10, ""); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("version without function error %v", err)
	}

	dbtest.Exec(t, pool, `update tasks set parent_task_id = $1 where id = $2`, uuid.UUID(tasks[0].ID), uuid.UUID(tasks[1].ID))
	for _, filter := range []TaskFilter{{RootOnly: true}, {App: &app, RootOnly: true}} {
		page, err := e.ListTasks(t.Context(), f.workspace, filter, 10, "")
		if err != nil || len(page.Tasks) != 4 {
			t.Fatalf("root-only tasks %+v: %d %v, want four", filter, len(page.Tasks), err)
		}
		for _, task := range page.Tasks {
			if task.ID == tasks[1].ID {
				t.Fatalf("root-only listing has the spawned task")
			}
		}
	}

	dbtest.Exec(t, pool, `
with rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select workload_id, 2, spec, spec_digest, source_sha256 from releases where id = $1 returning id, workload_id)
insert into tasks (workspace_id, workload_id, release_id, status, max_attempts)
select $2, rel.workload_id, rel.id, 'queued', 1 from rel, generate_series(1, 3)`, f.release, uuid.UUID(f.workspace))
	page, err = e.ListTasks(t.Context(), f.workspace, TaskFilter{App: &app, Function: &fn, Version: &one}, 2, "")
	if err != nil || len(page.Tasks) != 2 || page.Tasks[0].ID != tasks[4].ID || page.Tasks[1].ID != tasks[3].ID {
		t.Fatalf("version 1 tasks beneath newer ones %+v %v, want its two newest", page.Tasks, err)
	}
}

func TestRerunSubmitsTheSameInputToTheSameRelease(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"runtime": "python", "max_pending_tasks": 10}`)
	upstream := submit(t, e, f, 1)[0]
	original := submitInputs(t, e, f, dependentInput(upstream.ID))[0]
	by := identity.UserID(dbtest.One[uuid.UUID](t, pool, "insert into users (email) values ('rerun@example.com') returning id"))
	rerun, err := e.RerunTask(t.Context(), f.workspace, original.ID, &by)
	if err != nil {
		t.Fatal(err)
	}
	if rerun.ID == original.ID || rerun.Release != f.release || pendingReason(t, e, f, rerun.ID) != PendingDependencies {
		t.Fatalf("rerun %+v, want a new task on the release waiting on the same upstream", rerun)
	}
	if same := dbtest.One[bool](t, pool, `select a.data = b.data from task_inputs a, task_inputs b
	                                       where a.task_id = $1 and b.task_id = $2`, uuid.UUID(original.ID), uuid.UUID(rerun.ID)); !same {
		t.Fatalf("rerun input matches %v", same)
	}
	if _, err := e.RerunTask(t.Context(), f.workspace, TaskID(uuid.New()), &by); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rerun of unknown task %v", err)
	}
}

func TestStopContainerLosesItsAttemptsForRetry(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10, "retry_policy": {"max_attempts": 2}}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	task := submit(t, e, f, 1)[0]
	if claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0); err != nil || len(claimed) != 1 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	stopped, err := e.StopContainer(t.Context(), CallerUser, f.workspace, container)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.State != ContainerDraining || stopped.RunningTasks != 0 {
		t.Fatalf("stopped container %s with %d running, want draining with none", stopped.State, stopped.RunningTasks)
	}
	if s := status(t, pool, task.ID); s != TaskQueued {
		t.Fatalf("task after container stop %s, want queued for retry", s)
	}
	commands, err := e.HostCommands(t.Context(), host)
	if err != nil || len(commands.Stop) != 1 || commands.Stop[0].Container != container {
		t.Fatalf("host commands %+v %v, want a stop", commands, err)
	}
	if _, err := e.StopContainer(t.Context(), CallerUser, f.workspace, ContainerID(uuid.New())); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop of unknown container %v", err)
	}
}

func TestWorkingTreeReleaseRunsWhileTheDeploymentIsStopped(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10, "autoscaler": {"max_containers": 1}, "resources": {"cpu_millis": 1000, "memory_mib": 256}}`)
	run := dbtest.One[uuid.UUID](t, pool, `insert into releases (workload_id, spec, spec_digest, source_sha256)
	    select workload_id, spec, sha256('run'), source_sha256 from releases where id = $1 returning id`, f.release)
	dbtest.Exec(t, pool, `update workloads set desired_state = 'stopped'`)
	if _, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(1)}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("deployed submit to a stopped workload %v", err)
	}
	if _, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "missing", Inputs: jsonInputs(1)}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("submit to a function nobody deployed %v", err)
	}
	if _, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Release: &f.release, Inputs: jsonInputs(1)}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("submit to a stopped deployed version %v", err)
	}
	tasks, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Release: &run, Inputs: jsonInputs(1)})
	if err != nil || tasks[0].Release != run || tasks[0].Version != nil {
		t.Fatalf("working-tree submit %+v %v", tasks, err)
	}
	result, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler))
	if err != nil || result.Created != 1 {
		t.Fatalf("plan %+v %v, want one container for the working-tree release", result, err)
	}
	dbtest.Exec(t, pool, `update apps set state = 'paused'`)
	if _, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(1)}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("deployed submit to a paused app %v", err)
	}
	if _, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Release: &run, Inputs: jsonInputs(1)}); err != nil {
		t.Fatalf("working-tree submit to a paused app %v", err)
	}
	if _, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if live := dbtest.One[int](t, pool, `select count(*) from containers where release_id = $1 and state not in ('stopped', 'draining')`, run); live != 1 {
		t.Fatalf("working-tree containers %d", live)
	}
}

// A line whose transaction commits after a later line is still delivered:
// readers hold back lines that an older running transaction may precede.
func TestLogReadersNeverSkipLinesThatCommitOutOfOrder(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 2)
	submit(t, e, f, 2)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 2, 0)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	source := LogSource{Kind: LogsOfContainer, ID: uuid.UUID(container)}
	read := func(after int64) []LogEntry {
		t.Helper()
		var out []LogEntry
		err := e.StreamLogs(t.Context(), l, f.workspace, source, LogQuery{After: after}, func(batch []LogEntry) error {
			out = append(out, batch...)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	line := func(n int, data string) []LogLine {
		return []LogLine{{Attempt: claimed[n].Attempt, Stream: LogStdout, Data: data, Time: time.Now()}}
	}

	slow, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Rollback(t.Context()) }()
	if _, err := New(slow).InsertLogs(t.Context(), InsertLogsParams{
		AttemptIds: []uuid.UUID{uuid.UUID(claimed[0].Attempt)}, Streams: []string{"stdout"}, Data: []string{"first"},
		LoggedAt: []time.Time{time.Now()}, ContainerID: uuid.UUID(container), HostID: host.Ref(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.AppendLogs(t.Context(), host, container, line(1, "second")); err != nil {
		t.Fatal(err)
	}
	e.LogSettle = 100 * time.Millisecond
	if got := read(0); len(got) != 0 {
		t.Fatalf("read while an older writer runs returned %+v", got)
	}
	e.LogSettle = testkit.WaitLimit
	if err := slow.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := read(0)
	if len(first) != 2 || first[0].Data != "first" || first[1].Data != "second" {
		t.Fatalf("lines after both commit %+v, want first then second", first)
	}
	if err := e.AppendLogs(t.Context(), host, container, line(0, "third")); err != nil {
		t.Fatal(err)
	}
	if got := read(first[1].ID); len(got) != 1 || got[0].Data != "third" {
		t.Fatalf("resumed lines %+v, want third", got)
	}
}

func TestLogsByWorkloadAndContainerWithTail(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	e.LogSettle = testkit.WaitLimit
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 2)
	submit(t, e, f, 2)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 2, 0)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	var lines []LogLine
	for n := range 5 {
		lines = append(lines, LogLine{Attempt: claimed[n%2].Attempt, Stream: LogStdout, Data: string(rune('a' + n)), Time: time.Now()})
	}
	if err := e.AppendLogs(t.Context(), host, container, lines); err != nil {
		t.Fatal(err)
	}
	workload := dbtest.One[uuid.UUID](t, pool, "select workload_id from releases where id = $1", f.release)
	read := func(source LogSource, tail int) string {
		var out string
		err := e.StreamLogs(t.Context(), l, f.workspace, source, LogQuery{Tail: tail}, func(batch []LogEntry) error {
			for _, entry := range batch {
				out += entry.Data
				if entry.Container != container {
					t.Errorf("line %q names container %s, want the one that wrote it, %s", entry.Data, entry.Container, container)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := read(LogSource{Kind: LogsOfWorkload, ID: workload}, 0); got != "abcde" {
		t.Fatalf("workload logs %q", got)
	}
	if got := read(LogSource{Kind: LogsOfContainer, ID: uuid.UUID(container)}, 2); got != "de" {
		t.Fatalf("container tail %q", got)
	}
	if got := read(LogSource{Kind: LogsOfTask, ID: uuid.UUID(claimed[0].Task)}, 0); got != "ace" {
		t.Fatalf("task logs %q", got)
	}
	err = e.CheckLogSource(t.Context(), f.workspace, LogSource{Kind: LogsOfContainer, ID: uuid.New()})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown container logs %v", err)
	}
}

func printed(data ...string) []ContainerLogLine {
	lines := make([]ContainerLogLine, len(data))
	for n, d := range data {
		lines[n] = ContainerLogLine{LogLine: LogLine{Stream: LogStdout, Data: d, Time: time.Now()}}
	}
	return lines
}

func TestAWorkloadsOutputIsWhatItsContainersPrint(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	e.LogSettle = testkit.WaitLimit
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	submit(t, e, f, 1)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	duringTask := func(data string) {
		t.Helper()
		if err := e.AppendLogs(t.Context(), host, container, []LogLine{{Attempt: claimed[0].Attempt, Stream: LogStdout, Data: data, Time: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	outsideTasks := func(data string) {
		t.Helper()
		if err := e.AppendContainerLogs(t.Context(), host, container, printed(data)); err != nil {
			t.Fatal(err)
		}
	}
	outsideTasks("1")
	duringTask("2")
	outsideTasks("3")
	sources := map[string]func(LogQuery, func([]ContainerLogEntry) error) error{
		"workload": func(query LogQuery, emit func([]ContainerLogEntry) error) error {
			return e.StreamWorkloadOutput(t.Context(), l, f.workspace, f.workload, query, emit)
		},
		"container": func(query LogQuery, emit func([]ContainerLogEntry) error) error {
			return e.StreamContainerOutput(t.Context(), l, CallerUser, f.workspace, container, query, emit)
		},
	}
	stored := "123"
	for name, read := range sources {
		for tail, want := range map[int]string{0: stored, 2: stored[len(stored)-2:], 9: stored} {
			var out string
			err := read(LogQuery{Tail: tail}, func(batch []ContainerLogEntry) error {
				for _, entry := range batch {
					out += entry.Data
					if entry.Container != container {
						t.Errorf("line %q names container %s, want the one that wrote it, %s", entry.Data, entry.Container, container)
					}
				}
				return nil
			})
			if err != nil || out != want {
				t.Errorf("output of the %s with a tail of %d is %q, %v; want %q", name, tail, out, err, want)
			}
		}
		followed := errors.New("followed")
		var out string
		err := read(LogQuery{Follow: true, Heartbeat: testkit.WaitLimit}, func(batch []ContainerLogEntry) error {
			for _, entry := range batch {
				out += entry.Data
			}
			switch {
			case len(batch) == 0 || len(out) < len(stored):
			case out == stored:
				duringTask("4")
			case out == stored+"4":
				outsideTasks("5")
			default:
				return followed
			}
			return nil
		})
		stored += "45"
		if !errors.Is(err, followed) || out != stored {
			t.Errorf("followed output of the %s is %q, %v; want %q", name, out, err, stored)
		}
	}
	other := deployedFunction(t, pool, `{}`)
	err = e.StreamWorkloadOutput(t.Context(), l, other.workspace, f.workload, LogQuery{}, func([]ContainerLogEntry) error { return nil })
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("output read from another workspace: %v; want not found", err)
	}
}

func TestAPreviewsOutputIsWhatItsCallsAndContainersPrint(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	e.LogSettle = testkit.WaitLimit
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	submit(t, e, f, 1)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	called := func(data string) {
		t.Helper()
		if err := e.AppendLogs(t.Context(), host, container, []LogLine{{Attempt: claimed[0].Attempt, Stream: LogStdout, Data: data, Time: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.AppendContainerLogs(t.Context(), host, container, printed("loaded")); err != nil {
		t.Fatal(err)
	}
	called("called")
	var got []string
	var cursor int64
	finished := func(context.Context) (bool, error) { return len(got) == 3, nil }
	emit := func(batch []ContainerLogEntry) error {
		for _, entry := range batch {
			got, cursor = append(got, entry.Data), entry.ID
		}
		if len(batch) > 0 && len(got) == 2 {
			called("called while followed")
		}
		return nil
	}
	ctx, stop := context.WithTimeout(t.Context(), testkit.WaitLimit)
	defer stop()
	if err := e.StreamPreviewOutput(ctx, l, f.workload, f.release, LogQuery{Follow: true, Heartbeat: testkit.WaitLimit}, finished, emit); err != nil {
		t.Fatal(err)
	}
	if want := []string{"loaded", "called", "called while followed"}; !slices.Equal(got, want) {
		t.Fatalf("the preview's output %q, want %q", got, want)
	}
	if err := e.AppendContainerLogs(t.Context(), host, container, printed("stopping")); err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := e.StreamPreviewOutput(t.Context(), l, f.workload, f.release, LogQuery{After: cursor}, finished, emit); err != nil || !slices.Equal(got, []string{"stopping"}) {
		t.Fatalf("output after the cursor %q, %v", got, err)
	}
}

func TestWorkloadOutputNeverSkipsLinesThatCommitOutOfOrder(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedWorkload(t, pool, "tools", "endpoint", "web", `{}`)
	slowHost, slowContainer := placedContainer(t, pool, f, ContainerReady, 1)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	read := func(after int64) []ContainerLogEntry {
		t.Helper()
		var out []ContainerLogEntry
		err := e.StreamWorkloadOutput(t.Context(), l, f.workspace, f.workload, LogQuery{After: after}, func(batch []ContainerLogEntry) error {
			out = append(out, batch...)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	slow, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Rollback(t.Context()) }()
	if err := e.appendContainerLogs(t.Context(), slow, slowHost, slowContainer, printed("first")); err != nil {
		t.Fatal(err)
	}
	if err := e.AppendContainerLogs(t.Context(), host, container, printed("second")); err != nil {
		t.Fatal(err)
	}
	e.LogSettle = 100 * time.Millisecond
	if got := read(0); len(got) != 0 {
		t.Fatalf("read while the other container's batch is uncommitted returned %+v; want nothing yet", got)
	}
	e.LogSettle = testkit.WaitLimit
	if err := slow.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	both := read(0)
	if len(both) != 2 || both[0].Data != "first" || both[1].Data != "second" {
		t.Fatalf("lines after both commit %+v; want first then second", both)
	}
	if err := e.AppendContainerLogs(t.Context(), slowHost, slowContainer, printed("third")); err != nil {
		t.Fatal(err)
	}
	if got := read(both[1].ID); len(got) != 1 || got[0].Data != "third" {
		t.Fatalf("lines after the cursor %+v; want third", got)
	}
}

func TestLogsAreKeptForThePlansRetention(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	longer := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	shorter := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	ownerless := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	unwaive(t, pool, shorter, billing.NanosPerUSD)
	kept := func(f releaseFixture) time.Duration {
		t.Helper()
		retention, err := billing.Retention(t.Context(), pool, uuid.UUID(f.workspace))
		if err != nil {
			t.Fatal(err)
		}
		return retention
	}
	long, short := kept(longer), kept(shorter)
	if short >= long {
		t.Fatalf("the account's own plan keeps %s and a complimentary one %s; want the complimentary one longer", short, long)
	}
	all := []releaseFixture{longer, shorter, ownerless}
	for _, f := range all {
		host, container := placedContainer(t, pool, f, ContainerReady, 1)
		submit(t, e, f, 1)
		claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim %v %v", claimed, err)
		}
		early := LogLine{Attempt: claimed[0].Attempt, Stream: LogStdout, Data: "task", Time: time.Now().Add(-long - time.Hour)}
		if err := e.AppendLogs(t.Context(), host, container, []LogLine{early}); err != nil {
			t.Fatal(err)
		}
		if err := e.AppendContainerLogs(t.Context(), host, container, printed("output")); err != nil {
			t.Fatal(err)
		}
	}
	dbtest.Exec(t, pool, "delete from workspace_members where workspace_id = $1", uuid.UUID(ownerless.workspace))
	lines := func(f releaseFixture) [2]int {
		t.Helper()
		return [2]int{
			dbtest.One[int](t, pool, "select count(*) from task_logs where workload_id = $1", f.workload),
			dbtest.One[int](t, pool, "select count(*) from container_logs where workload_id = $1", f.workload),
		}
	}
	after := func(ago time.Duration) {
		t.Helper()
		dbtest.Exec(t, pool, "update tasks set status = 'succeeded', finished_at = now() - make_interval(secs => $1)", ago.Seconds())
		dbtest.Exec(t, pool, "update container_logs set logged_at = now() - make_interval(secs => $1)", ago.Seconds())
		retentions, err := billing.Retentions(t.Context(), pool)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PruneLogs(t.Context(), retentions); err != nil {
			t.Fatal(err)
		}
	}

	retentions, err := billing.Retentions(t.Context(), pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PruneLogs(t.Context(), retentions); err != nil {
		t.Fatal(err)
	}
	for _, f := range all {
		if got := lines(f); got != [2]int{1, 1} {
			t.Fatalf("a running task's early line and its container's output are %v after a prune; want both kept", got)
		}
	}
	after(short - time.Minute)
	for _, f := range all {
		if got := lines(f); got != [2]int{1, 1} {
			t.Fatalf("within the shorter retention %v task and output lines remain; want both", got)
		}
	}
	after(short + time.Minute)
	if a, b := lines(shorter), lines(longer); a != [2]int{0, 0} || b != [2]int{1, 1} {
		t.Fatalf("past the shorter retention %v and %v remain; want none and the 2 kept under the longer one", a, b)
	}
	after(long + time.Minute)
	if got := lines(longer); got != [2]int{0, 0} {
		t.Fatalf("past the longer retention %v remain; want none", got)
	}
	if got := lines(ownerless); got != [2]int{1, 1} {
		t.Fatalf("a workspace with no owner has %v lines after every prune; want both kept", got)
	}
}
