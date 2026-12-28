package execution

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestCancelQueuedAndRunningTasks(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	tasks := submit(t, e, f, 2)

	queued, err := e.CancelTask(t.Context(), f.workspace, tasks[1].ID)
	if err != nil || queued.Status != TaskCancelled || queued.FinishedAt == nil {
		t.Fatalf("cancel queued: %+v, %v", queued, err)
	}

	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
	if err != nil || len(claimed) != 1 || claimed[0].Task != tasks[0].ID {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	running, err := e.CancelTask(t.Context(), f.workspace, tasks[0].ID)
	if err != nil || running.Status != TaskCancelled {
		t.Fatalf("cancel running: %+v, %v", running, err)
	}
	attempt := dbtest.One[string](t, pool, "select state from attempts where id = $1", claimed[0].Attempt.String())
	if AttemptState(attempt) != AttemptCancelled {
		t.Fatalf("attempt %s, want cancelled", attempt)
	}
	commands, err := e.HostCommands(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands.Cancel) != 1 || commands.Cancel[0].Attempt != claimed[0].Attempt {
		t.Fatalf("cancel commands %+v", commands.Cancel)
	}
	actions, err := e.ApplyReport(t.Context(), host, ContainerReport{
		Container: container, Phase: ReportReady, Running: []AttemptID{claimed[0].Attempt},
	})
	if err != nil || len(actions.Cancel) != 1 || actions.Cancel[0].Attempt != claimed[0].Attempt {
		t.Fatalf("a report still running the cancelled attempt is answered %+v, %v; want its cancel", actions.Cancel, err)
	}
	late := AttemptOutcome{Attempt: claimed[0].Attempt, State: AttemptSucceeded, Result: []byte("1")}
	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: late}})[0]; !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("late completion: got %v, want ErrStaleAttempt", err)
	}
	if status(t, pool, tasks[0].ID) != TaskCancelled {
		t.Fatal("late completion changed a cancelled task")
	}
	if _, err := e.TaskResult(t.Context(), f.workspace, tasks[0].ID); !errors.Is(err, ErrNoResult) {
		t.Fatalf("result of cancelled task: got %v, want ErrNoResult", err)
	}

	more := submit(t, e, f, 3)
	claimed, err = e.ClaimTasks(t.Context(), l, host, container, 1, 0)
	if err != nil || len(claimed) != 1 || claimed[0].Task != more[0].ID {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if _, err := e.CancelTask(t.Context(), f.workspace, more[2].ID); err != nil {
		t.Fatal(err)
	}
	unknown := TaskID(uuid.New())
	result, err := e.CancelTasks(t.Context(), f.workspace, []TaskID{more[0].ID, more[1].ID, more[2].ID, unknown})
	if err != nil || len(result.Cancelled) != 2 || len(result.Skipped) != 2 || result.Skipped[1] != unknown {
		t.Fatalf("cancel of a running, a queued, a cancelled and an unknown task: %+v, %v", result, err)
	}
	if err := pool.QueryRow(t.Context(), "select state from attempts where id = $1", claimed[0].Attempt.String()).Scan(&attempt); err != nil || AttemptState(attempt) != AttemptCancelled {
		t.Fatalf("cancelled task's attempt %s %v, want cancelled", attempt, err)
	}
}

func TestFollowLogsEndsWhenTaskFinishes(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	tasks := submit(t, e, f, 1)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatal(err)
	}
	attempt := claimed[0].Attempt
	line := func(data string) LogLine {
		return LogLine{Attempt: attempt, Stream: LogStdout, Data: data, Time: time.Now()}
	}
	source := LogSource{Kind: LogsOfTask, ID: uuid.UUID(tasks[0].ID)}
	following, stop := context.WithTimeout(t.Context(), testkit.WaitLimit)
	defer stop()
	beat, blanks := errors.New("a heartbeat"), 0
	if err := e.StreamLogs(following, l, f.workspace, source, LogQuery{Follow: true, Heartbeat: untilWoken}, func([]LogEntry) error {
		return beat
	}); !errors.Is(err, beat) {
		t.Fatalf("a followed stream of a silent task ended with %v, want an empty batch at once", err)
	}
	if err := e.AppendLogs(t.Context(), host, container, []LogLine{line("one\n"), line("two\x00\n")}); err != nil {
		t.Fatal(err)
	}

	if err := e.StreamLogs(following, l, f.workspace, source, LogQuery{Follow: true, Heartbeat: 10 * time.Millisecond}, func(batch []LogEntry) error {
		if len(batch) == 0 {
			blanks++
		}
		if blanks == 2 {
			return beat
		}
		return nil
	}); !errors.Is(err, beat) {
		t.Fatalf("an idle followed stream ended with %v, want a heartbeat", err)
	}

	got := make(chan []LogEntry, 16)
	done := make(chan error, 1)
	go func() {
		done <- e.StreamLogs(following, l, f.workspace, source, LogQuery{Follow: true, Heartbeat: untilWoken}, func(batch []LogEntry) error {
			if len(batch) > 0 {
				got <- batch
			}
			return nil
		})
	}()
	next := func() []LogEntry {
		t.Helper()
		select {
		case batch := <-got:
			return batch
		case err := <-done:
			t.Fatalf("the stream ended while the task runs: %v", err)
			return nil
		}
	}
	first := next()
	if len(first) != 2 || first[0].Data != "one\n" || first[1].Data != "two�\n" {
		t.Fatalf("first batch %+v", first)
	}
	if err := e.AppendLogs(t.Context(), host, container, []LogLine{line("three\n")}); err != nil {
		t.Fatal(err)
	}
	if second := next(); len(second) != 1 || second[0].Data != "three\n" || second[0].ID <= first[1].ID {
		t.Fatalf("second batch %+v", second)
	}
	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
		Attempt: attempt, State: AttemptSucceeded, Result: []byte("1"),
	}}})[0]; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || following.Err() != nil {
		t.Fatalf("the stream did not end with its task: %v, %v", err, following.Err())
	}

	other, _ := placedContainer(t, pool, f, ContainerReady, 1)
	if err := e.AppendLogs(t.Context(), other, container, []LogLine{line("forged\n")}); err != nil {
		t.Fatal(err)
	}
	lines := dbtest.One[int](t, pool, "select count(*) from task_logs")
	if lines != 3 {
		t.Fatalf("%d stored lines, want 3", lines)
	}
}
