package execution

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const callbackSpec = `{"retry_policy": {"max_attempts": 2}, "callback_url": "https://hooks.example.com/t"}`

func TestContainerPrincipalNeedsTheAssignedHostAndARunningTask(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := NewExecution(pool)
	f := runningAttempt(t, pool, callbackSpec, 2)
	container, task := f.container, f.task

	p, err := e.ContainerPrincipal(ctx, f.host, container, &task)
	if err != nil {
		t.Fatal(err)
	}
	if p.Container != uuid.UUID(container) || *p.Attempt != uuid.UUID(f.attempt) || *p.RootTask != uuid.UUID(f.task) || p.Workspace.Name == "" {
		t.Fatalf("principal %+v", p)
	}
	if _, err := e.ContainerPrincipal(ctx, compute.HostID(uuid.New()), container, nil); !errors.Is(err, ErrNotAssigned) {
		t.Fatalf("another host = %v", err)
	}
	other := TaskID(uuid.New())
	if _, err := e.ContainerPrincipal(ctx, f.host, container, &other); !errors.Is(err, ErrTaskNotRunningHere) {
		t.Fatalf("a task that does not run here = %v", err)
	}

	if err := e.CompleteAttempts(ctx, f.host, []Completion{{Container: container, Outcome: AttemptOutcome{
		Attempt: f.attempt, State: AttemptSucceeded, Result: &Payload{Encoding: EncodingJSON, Data: []byte("1")},
	}}})[0]; err != nil {
		t.Fatal(err)
	}
	if _, err := e.ContainerPrincipal(ctx, f.host, container, &task); !errors.Is(err, ErrTaskNotRunningHere) {
		t.Fatalf("a finished task = %v", err)
	}
	if _, err := pool.Exec(ctx, "update containers set state = 'stopped', stopped_at = now()"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ContainerPrincipal(ctx, f.host, container, nil); !errors.Is(err, ErrNotAssigned) {
		t.Fatalf("a stopped container = %v", err)
	}
}

func TestSpawnedTasksRecordTheirLineage(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	starter := identity.UserID(dbtest.One[uuid.UUID](t, pool, "insert into users (email) values ('starter@example.com') returning id"))
	roots, err := e.Submit(ctx, SubmitRequest{
		Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(1), SubmittedBy: &starter,
	})
	if err != nil {
		t.Fatal(err)
	}
	root := roots[0]
	if root.Root != root.ID || root.Parent != nil {
		t.Fatalf("a root task = %+v", root)
	}
	children, err := e.Submit(ctx, SubmitRequest{
		Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(2),
		Parent: &root.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := e.Submit(ctx, SubmitRequest{
		Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(1),
		Parent: &children[0].ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := e.GetTask(ctx, listen(t, pool), f.workspace, grandchild[0].ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if *view.Parent != children[0].ID || view.Root != root.ID {
		t.Fatalf("grandchild lineage parent=%v root=%v", view.Parent, view.Root)
	}
	if view.SubmittedBy == nil || *view.SubmittedBy != starter {
		t.Fatalf("the grandchild was started by %v, want its root's starter", view.SubmittedBy)
	}
}

func callbackEvents(t *testing.T, pool *pgxpool.Pool, task TaskID) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), "select event || ':' || attempt from task_callbacks where task_id = $1 order by id", uuid.UUID(task))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events []string
	for rows.Next() {
		var event string
		if err := rows.Scan(&event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	return events
}

func TestTransitionsRecordTheReleaseCallbacks(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := NewExecution(pool)

	f := runningAttempt(t, pool, callbackSpec, 2)
	failure := &Failure{Kind: FailureUserError, Type: "ValueError", Message: "nope"}
	finish(t, e, f, AttemptFailed, failure)
	if got := callbackEvents(t, pool, f.task); len(got) != 1 || got[0] != "retry:1" {
		t.Fatalf("after a retried failure: %v", got)
	}
	var stored []byte
	if err := pool.QueryRow(ctx, "select failure from task_callbacks where task_id = $1", uuid.UUID(f.task)).Scan(&stored); err != nil || len(stored) == 0 {
		t.Fatalf("retry failure = %s, %v", stored, err)
	}

	if _, err := e.CancelTask(ctx, f.workspace, f.task); err != nil {
		t.Fatal(err)
	}
	if got := callbackEvents(t, pool, f.task); len(got) != 2 || got[1] != "cancelled:1" {
		t.Fatalf("after cancel: %v", got)
	}

	quiet := runningAttempt(t, pool, `{}`, 1)
	finish(t, e, quiet, AttemptSucceeded, nil)
	if got := callbackEvents(t, pool, quiet.task); len(got) != 0 {
		t.Fatalf("without callback_url: %v", got)
	}
}
