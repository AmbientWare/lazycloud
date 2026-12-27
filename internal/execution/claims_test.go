package execution

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestConcurrentClaimsNeverShareATask(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 1000, "timeout_seconds": 60}`)
	submit(t, e, f, 200)

	const containers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[TaskID]int{}
	for range containers {
		host, container := placedContainer(t, pool, f, ContainerReady, 4)
		wg.Go(func() {
			for {
				claimed, err := e.ClaimTasks(t.Context(), l, host, container, 4, 0)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				if len(claimed) == 0 {
					return
				}
				for _, c := range claimed {
					err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
						Attempt: c.Attempt, State: AttemptSucceeded, Result: []byte("1"),
					}}})[0]
					if err != nil {
						t.Errorf("complete: %v", err)
					}
				}
				mu.Lock()
				for _, c := range claimed {
					seen[c.Task]++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(seen) != 200 {
		t.Fatalf("claimed %d distinct tasks, want 200", len(seen))
	}
	for task, n := range seen {
		if n != 1 {
			t.Fatalf("task %s claimed %d times", task, n)
		}
	}
}

func TestClaimRequiresAReadyContainerOnTheHost(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	submit(t, e, f, 3)

	host, starting := placedContainer(t, pool, f, ContainerStarting, 1)
	if claimed, err := e.ClaimTasks(t.Context(), l, host, starting, 1, 0); err != nil || len(claimed) != 0 {
		t.Fatalf("starting container claimed %d tasks, err %v", len(claimed), err)
	}
	owner, ready := placedContainer(t, pool, f, ContainerReady, 1)
	if _, err := e.ClaimTasks(t.Context(), l, host, ready, 1, 0); !errors.Is(err, ErrNotAssigned) {
		t.Fatalf("another host's container: got %v, want ErrNotAssigned", err)
	}
	claimed, err := e.ClaimTasks(t.Context(), l, owner, ready, 5, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ready container claimed %d tasks, err %v; want one per slot", len(claimed), err)
	}
	if again, err := e.ClaimTasks(t.Context(), l, owner, ready, 5, 0); err != nil || len(again) != 0 {
		t.Fatalf("full container claimed %d more, err %v", len(again), err)
	}
}

type claimResult struct {
	tasks []ClaimedTask
	err   error
}

func claimWaiting(t *testing.T, pool *pgxpool.Pool, l *database.Listener, host compute.HostID, container ContainerID) <-chan claimResult {
	t.Helper()
	return afterFirstPass(t, pool, func(e *Execution) {
		if _, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0); err != nil {
			t.Fatal(err)
		}
	}, func(e *Execution) claimResult {
		claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, time.Minute)
		return claimResult{claimed, err}
	})
}

func TestWaitingClaimsWakeOnSubmitAndReady(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)

	claim := claimWaiting(t, pool, l, host, container)
	submit(t, e, f, 1)
	if got := <-claim; got.err != nil || len(got.tasks) != 1 || string(got.tasks[0].Input) != `{"args": [1], "kwargs": {}}` {
		t.Fatalf("claimed %+v, %v; want the task submitted during the wait", got.tasks, got.err)
	}

	host, starting := placedContainer(t, pool, f, ContainerStarting, 1)
	submit(t, e, f, 1)
	claim = claimWaiting(t, pool, l, host, starting)
	if _, err := e.ApplyReport(t.Context(), host, ContainerReport{Container: starting, Phase: ReportReady, ObservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if got := <-claim; got.err != nil || len(got.tasks) != 1 {
		t.Fatalf("claimed %d, %v; want the ready report to wake the claim", len(got.tasks), got.err)
	}
}

func TestClaimCapsTotalInputBytes(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"runtime": "python", "max_pending_tasks": 10}`)
	input := TaskInput{Arguments: make([]byte, MaxPayloadBytes)}
	if _, err := e.Submit(t.Context(), SubmitRequest{
		Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: []TaskInput{input, input, input, input, input},
	}); err != nil {
		t.Fatal(err)
	}
	host, container := placedContainer(t, pool, f, ContainerReady, 5)

	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, c := range claimed {
		total += len(c.Input)
	}
	if want := MaxClaimInputBytes / MaxPayloadBytes; len(claimed) != want || total > MaxClaimInputBytes {
		t.Fatalf("claimed %d tasks with %d input bytes; want %d within %d", len(claimed), total, want, MaxClaimInputBytes)
	}
	claimed, err = e.ClaimTasks(t.Context(), l, host, container, 5, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("second claim got %d: %v", len(claimed), err)
	}
}

// The hooks around a failing handler say whether another attempt follows
// before the platform has recorded the failure.
func TestAClaimSaysWhetherAnotherAttemptFollowsAFailingHandler(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	for spec, want := range map[string][]bool{
		`{"max_pending_tasks": 1}`:                                                                  {false},
		`{"max_pending_tasks": 1, "retry_policy": {"max_attempts": 2}}`:                             {true, false},
		`{"max_pending_tasks": 1, "retry_policy": {"max_attempts": 2, "retry_on": ["timeout"]}}`:    {false},
		`{"max_pending_tasks": 1, "retry_policy": {"max_attempts": 2, "retry_on": ["user_error"]}}`: {true, false},
	} {
		f := deployedFunction(t, pool, spec)
		submit(t, e, f, 1)
		host, container := placedContainer(t, pool, f, ContainerReady, 1)
		var got []bool
		for {
			claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(claimed) == 0 {
				break
			}
			got = append(got, claimed[0].RetryOnError)
			finish(t, e, attemptFixture{attempt: claimed[0].Attempt, host: host, container: container}, AttemptFailed,
				&Failure{Kind: FailureUserError, Type: "ValueError", Message: "bad"})
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: the attempts said %v, want %v", spec, got, want)
		}
	}
}

func TestCompletionIsFencedByContainerAndHost(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	submit(t, e, f, 1)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	_, otherContainer := placedContainer(t, pool, f, ContainerReady, 1)
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %d, %v", len(claimed), err)
	}
	result := []byte(`5500`)
	success := AttemptOutcome{Attempt: claimed[0].Attempt, State: AttemptSucceeded, Result: result}

	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: otherContainer, Outcome: success}})[0]; !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("wrong container: got %v, want ErrStaleAttempt", err)
	}
	if err := e.CompleteAttempts(t.Context(), compute.HostID(uuid.New()), []Completion{{Container: container, Outcome: success}})[0]; !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("wrong host: got %v, want ErrStaleAttempt", err)
	}
	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: success}})[0]; err != nil {
		t.Fatal(err)
	}
	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: success}})[0]; !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("duplicate: got %v, want ErrStaleAttempt", err)
	}
	got, err := e.TaskResult(t.Context(), f.workspace, claimed[0].Task)
	if err != nil || string(got.Value) != "5500" {
		t.Fatalf("result %q, err %v", got.Value, err)
	}
}

func TestAnUndoneClaimLeavesNoTrace(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10, "retry_policy": {"max_attempts": 1}}`)
	submit(t, e, f, 2)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	_, otherContainer := placedContainer(t, pool, f, ContainerReady, 1)
	claim := func() ClaimedTask {
		t.Helper()
		claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim: %d, %v", len(claimed), err)
		}
		return claimed[0]
	}
	undo := func(on ContainerID, attempt AttemptID) error {
		t.Helper()
		return e.CompleteAttempts(t.Context(), host, []Completion{{Container: on, Outcome: AttemptOutcome{Attempt: attempt, State: AttemptUnstarted}}})[0]
	}
	first := claim()
	if err := undo(otherContainer, first.Attempt); !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("wrong container: got %v, want ErrStaleAttempt", err)
	}
	if err := undo(container, first.Attempt); err != nil {
		t.Fatal(err)
	}
	if err := undo(container, first.Attempt); !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("undone twice: got %v, want ErrStaleAttempt", err)
	}
	task, err := e.GetTask(t.Context(), l, f.workspace, first.Task, 0)
	if err != nil || task.Status != TaskQueued || task.StartedAt != nil {
		t.Fatalf("the task of an undone claim: %+v, %v", task, err)
	}
	again := claim()
	if again.Task != first.Task || again.Number != 1 || again.MaxAttempts != first.MaxAttempts {
		t.Fatalf("claimed %+v after undoing %+v; want the same task's first attempt", again, first)
	}
}
