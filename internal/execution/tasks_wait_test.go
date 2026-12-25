package execution

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func finishTasks(t *testing.T, pool *pgxpool.Pool, size int, tasks ...Task) {
	t.Helper()
	ids := make([]uuid.UUID, len(tasks))
	for n, task := range tasks {
		ids[n] = uuid.UUID(task.ID)
	}
	if size < 0 {
		dbtest.Exec(t, pool, `update tasks set status = 'failed', finished_at = now(),
failure = '{"kind": "user_error", "message": "no"}' where id = any($1)`, ids)
		return
	}
	dbtest.Exec(t, pool, "update tasks set status = 'succeeded', finished_at = now() where id = any($1)", ids)
	dbtest.Exec(t, pool, `insert into task_results (task_id, encoding, data)
select id, 'json', convert_to('"' || repeat('a', $2 - 2) || '"', 'UTF8') from unnest($1::uuid[]) id`, ids, size)
}

func taskIDs(tasks []Task) []TaskID {
	ids := make([]TaskID, len(tasks))
	for n, task := range tasks {
		ids[n] = task.ID
	}
	return ids
}

func TestWaitTasksReturnsOnlyFinishedTasksInRequestOrder(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 100}`)
	tasks := submit(t, e, f, 4)
	none, err := e.WaitTasks(t.Context(), l, f.workspace, taskIDs(tasks), 50*time.Millisecond)
	if err != nil || none.Finished == nil || len(none.Finished) != 0 || none.Missing == nil || len(none.Missing) != 0 {
		t.Fatalf("with nothing finished at the deadline: %+v, %v; want empty lists", none, err)
	}
	finishTasks(t, pool, 3, tasks[3], tasks[1])
	finishTasks(t, pool, -1, tasks[2])

	found, err := e.WaitTasks(t.Context(), l, f.workspace, taskIDs(tasks), 0)
	if err != nil || len(found.Missing) != 0 {
		t.Fatalf("missing %v, %v", found.Missing, err)
	}
	got := found.Finished
	if len(got) != 3 || got[0].Task.ID != tasks[1].ID || got[1].Task.ID != tasks[2].ID || got[2].Task.ID != tasks[3].ID {
		t.Fatalf("finished %+v, want tasks 1, 2 and 3", got)
	}
	if r := got[0].Result; r == nil || string(r.Data) != `"a"` || got[0].ResultOmitted {
		t.Fatalf("succeeded task %+v", got[0])
	}
	if got[1].Task.Status != TaskFailed || got[1].Task.Failure == nil || got[1].Result != nil || got[1].ResultOmitted {
		t.Fatalf("failed task %+v", got[1])
	}

	sized := submit(t, e, f, 2+maxInlineResults/maxInlineResult+1)
	finishTasks(t, pool, 3, sized[0])
	dbtest.Exec(t, pool, "update tasks set status = 'succeeded', finished_at = now() where id = $1", uuid.UUID(sized[1].ID))
	dbtest.Exec(t, pool, "insert into task_results (task_id, encoding, data) values ($1, 'cloudpickle', $2)",
		uuid.UUID(sized[1].ID), make([]byte, maxInlineResult*3/4+3))
	finishTasks(t, pool, maxInlineResult-1, sized[2:]...)
	found, err = e.WaitTasks(t.Context(), l, f.workspace, taskIDs(sized), 0)
	got = found.Finished
	if err != nil || len(got) != len(sized) {
		t.Fatalf("got %d tasks, %v", len(got), err)
	}
	for n, task := range got {
		omitted := n == 1 || n == len(sized)-1
		if task.ResultOmitted != omitted || (task.Result == nil) != omitted {
			t.Fatalf("task %d: inline %v, omitted %v; want only a result past its own budget and the one past the total omitted",
				n, task.Result != nil, task.ResultOmitted)
		}
	}
	if len(got[2].Result.Data) != maxInlineResult-1 {
		t.Fatalf("inline result has %d bytes", len(got[2].Result.Data))
	}
}

func TestWaitTasksWakesOnAFinishDuringTheWait(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	tasks := submit(t, e, f, 3)
	host, container := placedContainer(t, pool, f, ContainerReady, 3)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 3, 0)
	if err != nil || len(claimed) != 3 {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	last := claimed[len(claimed)-1]
	type got struct {
		wait TaskWait
		err  error
	}
	wait := afterFirstPass(t, pool, func(e *Execution) {
		if _, err := e.WaitTasks(t.Context(), l, f.workspace, taskIDs(tasks), 0); err != nil {
			t.Fatal(err)
		}
	}, func(e *Execution) got {
		found, err := e.WaitTasks(t.Context(), l, f.workspace, taskIDs(tasks), 10*time.Second)
		return got{found, err}
	})
	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
		Attempt: last.Attempt, State: AttemptSucceeded, Result: &Payload{Encoding: EncodingJSON, Data: []byte("7")},
	}}})[0]; err != nil {
		t.Fatal(err)
	}
	r := <-wait
	if finished := r.wait.Finished; r.err != nil || len(finished) != 1 || finished[0].Task.ID != last.Task ||
		finished[0].Result == nil || string(finished[0].Result.Data) != "7" {
		t.Fatalf("finished %+v, %v; want the task completed during the wait, with its result", finished, r.err)
	}

	first := claimed[0]
	if _, err := e.TaskResult(t.Context(), f.workspace, first.Task); !errors.Is(err, ErrTaskNotFinished) {
		t.Fatalf("result while running: got %v, want ErrTaskNotFinished", err)
	}
	type gotTask struct {
		task Task
		err  error
	}
	single := afterFirstPass(t, pool, func(e *Execution) {
		if _, err := e.GetTask(t.Context(), l, f.workspace, first.Task, 0); err != nil {
			t.Fatal(err)
		}
	}, func(e *Execution) gotTask {
		task, err := e.GetTask(t.Context(), l, f.workspace, first.Task, 10*time.Second)
		return gotTask{task, err}
	})
	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
		Attempt: first.Attempt, State: AttemptSucceeded, Result: &Payload{Encoding: EncodingJSON, Data: []byte("1")},
	}}})[0]; err != nil {
		t.Fatal(err)
	}
	if r := <-single; r.err != nil || r.task.Status != TaskSucceeded {
		t.Fatalf("single-task wait returned %s, %v; want the completion to wake it", r.task.Status, r.err)
	}
}

func TestWaitTasksReportsTasksOutsideTheWorkspaceAsMissing(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	tasks := submit(t, e, f, 3)
	finishTasks(t, pool, 3, tasks[1])
	other := dbtest.NewWorkspace(t, pool, "other")

	got, err := e.WaitTasks(t.Context(), l, identity.WorkspaceID(other), taskIDs(tasks), 0)
	if err != nil || len(got.Finished) != 0 || !slices.Equal(got.Missing, taskIDs(tasks)) {
		t.Fatalf("other workspace: %+v, %v; want every task missing", got, err)
	}
	unknown := TaskID(uuid.New())
	beforeWaitEnds, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	got, err = e.WaitTasks(beforeWaitEnds, l, f.workspace, []TaskID{tasks[0].ID, unknown, tasks[1].ID}, time.Hour)
	if err != nil || !slices.Equal(got.Missing, []TaskID{unknown}) ||
		len(got.Finished) != 1 || got.Finished[0].Task.ID != tasks[1].ID {
		t.Fatalf("unknown id: %+v, %v", got, err)
	}
}

func finishedIDs(t *testing.T, pool *pgxpool.Pool) func() map[uuid.UUID]bool {
	t.Helper()
	read := notifications(t, pool, database.ChannelTaskFinished)
	return func() map[uuid.UUID]bool {
		ids := map[uuid.UUID]bool{}
		for _, payload := range read() {
			for id := range strings.SplitSeq(payload, "\n") {
				ids[uuid.MustParse(id)] = true
			}
		}
		return ids
	}
}

func TestOnlyTerminalTransitionsNotifyFinishedTasks(t *testing.T) {
	t.Parallel()
	const spec = `{"runtime": "python", "max_pending_tasks": 10}`
	t.Run("logs then success or failure", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		l := listen(t, pool)
		f := deployedFunction(t, pool, spec)
		tasks := submit(t, e, f, 2)
		finished := finishedIDs(t, pool)
		host, container := placedContainer(t, pool, f, ContainerReady, 2)
		claimed, err := e.ClaimTasks(t.Context(), l, host, container, 2, 0)
		if err != nil || len(claimed) != 2 {
			t.Fatalf("claim: %v, %v", claimed, err)
		}
		if err := e.AppendLogs(t.Context(), host, container, []LogLine{
			{Attempt: claimed[0].Attempt, Stream: LogStdout, Data: "working\n", Time: time.Now()},
		}); err != nil {
			t.Fatal(err)
		}
		if got := finished(); len(got) != 0 {
			t.Fatalf("a claim and a log line notified %v", got)
		}
		if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
			Attempt: claimed[0].Attempt, State: AttemptSucceeded, Result: &Payload{Encoding: EncodingJSON, Data: []byte("1")},
		}}})[0]; err != nil {
			t.Fatal(err)
		}
		if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
			Attempt: claimed[1].Attempt, State: AttemptFailed, Failure: &Failure{Kind: FailureUserError, Message: "no"},
		}}})[0]; err != nil {
			t.Fatal(err)
		}
		if got := finished(); len(got) != 2 || !got[uuid.UUID(tasks[0].ID)] || !got[uuid.UUID(tasks[1].ID)] {
			t.Fatalf("finished %v, want both tasks", got)
		}
	})
	t.Run("cancel and dependents failing", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		f := deployedFunction(t, pool, spec)
		upstream := submit(t, e, f, 1)[0]
		dependent := submitInputs(t, e, f, dependentInput(upstream.ID))[0]
		finished := finishedIDs(t, pool)
		if _, err := e.CancelTask(t.Context(), f.workspace, upstream.ID); err != nil {
			t.Fatal(err)
		}
		if got := finished(); len(got) != 2 || !got[uuid.UUID(upstream.ID)] || !got[uuid.UUID(dependent.ID)] {
			t.Fatalf("finished %v, want the cancelled task and its dependent", got)
		}
	})
	t.Run("planning cancels a stopped workload's queue", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		f := deployedFunction(t, pool, `{"max_pending_tasks": 10, "resources": {"cpu_millis": 1000, "memory_mib": 256}}`)
		task := submit(t, e, f, 1)[0]
		finished := finishedIDs(t, pool)
		dbtest.Exec(t, pool, `update workloads set desired_state = 'stopped'`)
		if _, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		if got := finished(); len(got) != 1 || !got[uuid.UUID(task.ID)] {
			t.Fatalf("finished %v, want the cancelled task", got)
		}
	})
	t.Run("a load error fails the release's queue", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		e := NewExecution(pool)
		f := deployedFunction(t, pool, spec)
		task := submit(t, e, f, 1)[0]
		host, container := placedContainer(t, pool, f, ContainerReady, 1)
		finished := finishedIDs(t, pool)
		if _, err := e.ApplyReport(t.Context(), host, ContainerReport{Container: container, Phase: ReportExited, Exit: &ContainerExit{
			Reason: StopLoadError, LoadError: &Failure{Kind: FailureLoadError, Message: "no module"},
		}}); err != nil {
			t.Fatal(err)
		}
		if got := finished(); len(got) != 1 || !got[uuid.UUID(task.ID)] {
			t.Fatalf("finished %v, want the failed task", got)
		}
	})
}
