package execution

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func dependentInput(upstream ...TaskID) TaskInput {
	return TaskInput{
		Payload:   Payload{Encoding: EncodingCloudpickle, Data: []byte("pickle")},
		DependsOn: upstream,
	}
}

func TestDependentWaitsForUpstreamThenReceivesItsResult(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"runtime": "python", "max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 2)

	upstream := submit(t, e, f, 1)[0]
	dependent := submitInputs(t, e, f, dependentInput(upstream.ID))[0]
	view, err := e.readTask(t.Context(), f.workspace, dependent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Pending == nil || view.Pending.Reason != PendingDependencies {
		t.Fatalf("dependent pending %+v, want dependencies", view.Pending)
	}

	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 2, 0)
	if err != nil || len(claimed) != 1 || claimed[0].Task != upstream.ID || claimed[0].Root != upstream.ID {
		t.Fatalf("first claim %+v %v, want only the upstream rooted at itself", claimed, err)
	}
	result := Payload{Encoding: EncodingCloudpickle, Data: []byte("upstream result")}
	if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
		Attempt: claimed[0].Attempt, State: AttemptSucceeded, Result: &result,
	}}})[0]; err != nil {
		t.Fatal(err)
	}

	claimed, err = e.ClaimTasks(t.Context(), l, host, container, 2, 0)
	if err != nil || len(claimed) != 1 || claimed[0].Task != dependent.ID {
		t.Fatalf("second claim %+v %v, want the dependent", claimed, err)
	}
	deps := claimed[0].Dependencies
	if len(deps) != 1 || deps[0].Task != upstream.ID || string(deps[0].Result.Data) != "upstream result" {
		t.Fatalf("dependency results %+v", deps)
	}
}

func TestUnsuccessfulUpstreamFailsDependentsTransitively(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"runtime": "python", "max_pending_tasks": 10}`)

	a := submit(t, e, f, 1)[0]
	b := submitInputs(t, e, f, dependentInput(a.ID))[0]
	c := submitInputs(t, e, f, dependentInput(b.ID))[0]
	unrelated := submit(t, e, f, 1)[0]

	if _, err := e.CancelTask(t.Context(), f.workspace, a.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []TaskID{b.ID, c.ID} {
		if s, kind := status(t, pool, id), failureKind(t, pool, id); s != TaskFailed || kind != FailureDependencyFailed {
			t.Fatalf("dependent %s is %s (%s), want failed dependency_failed", id, s, kind)
		}
	}
	if s := status(t, pool, unrelated.ID); s != TaskQueued {
		t.Fatalf("unrelated task is %s", s)
	}

	late := submitInputs(t, e, f, dependentInput(a.ID))[0]
	if late.Status != TaskFailed || status(t, pool, late.ID) != TaskFailed {
		t.Fatalf("late dependent is %s, want failed", late.Status)
	}
}

func TestSubmitRejectsUpstreamOutsideTheWorkspace(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"runtime": "python", "max_pending_tasks": 10}`)
	theirs := deployedFunction(t, pool, `{"runtime": "python", "max_pending_tasks": 10}`)
	foreign := submit(t, e, theirs, 1)[0].ID
	for name, request := range map[string]SubmitRequest{
		"upstream": {Inputs: []TaskInput{dependentInput(foreign)}},
		"parent":   {Inputs: jsonInputs(1), Parent: &foreign},
	} {
		request.Workspace, request.App, request.Function = f.workspace, "reports", "summarize"
		if _, err := e.Submit(t.Context(), request); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Fatalf("submit naming another workspace's task as %s: %v, want an invalid request", name, err)
		}
	}
	var tasks int
	if err := pool.QueryRow(t.Context(), "select count(*) from tasks where workspace_id = $1", uuid.UUID(f.workspace)).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("%d tasks after a rejected submit (%v)", tasks, err)
	}
}

func TestOversizedDependencyResultsFailTheDependent(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"runtime": "python", "max_pending_tasks": 10}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 4)

	ups := submit(t, e, f, 4)
	dependent := submitInputs(t, e, f, dependentInput(ups[0].ID, ups[1].ID, ups[2].ID, ups[3].ID))[0]
	claimed, err := e.ClaimTasks(t.Context(), l, host, container, 4, 0)
	if err != nil || len(claimed) != 4 {
		t.Fatalf("claim %d %v", len(claimed), err)
	}
	result := Payload{Encoding: EncodingCloudpickle, Data: make([]byte, MaxPayloadBytes)}
	for _, c := range claimed {
		if err := e.CompleteAttempts(t.Context(), host, []Completion{{Container: container, Outcome: AttemptOutcome{
			Attempt: c.Attempt, State: AttemptSucceeded, Result: &result,
		}}})[0]; err != nil {
			t.Fatal(err)
		}
	}
	assertTooLarge := func(id TaskID) {
		t.Helper()
		task, err := e.readTask(t.Context(), f.workspace, id)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != TaskFailed || task.Failure == nil || task.Failure.Type != "DependenciesTooLarge" {
			encoded, _ := json.Marshal(task.Failure)
			t.Fatalf("dependent %s %s, want failed DependenciesTooLarge", task.Status, encoded)
		}
	}
	assertTooLarge(dependent.ID)

	late := submitInputs(t, e, f, dependentInput(ups[0].ID, ups[1].ID, ups[2].ID, ups[3].ID))[0]
	if late.Status != TaskFailed {
		t.Fatalf("late dependent submitted as %s", late.Status)
	}
	assertTooLarge(late.ID)
	if fits := submitInputs(t, e, f, dependentInput(ups[0].ID, ups[1].ID))[0]; fits.Status != TaskQueued {
		t.Fatalf("dependent within the cap is %s", fits.Status)
	}
}
