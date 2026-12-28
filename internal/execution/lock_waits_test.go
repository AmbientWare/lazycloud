package execution

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

const callable = `{"runtime": "python", "max_pending_tasks": 10}`

func activate(ctx context.Context, next releaseFixture) func(pgx.Tx) error {
	return func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "update workloads set active_release_id = $1 where id = $2", next.release, next.workload)
		return err
	}
}

func TestATaskSubmittedAsItsUpstreamSucceedsWaitsForNothing(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, callable)
	_, container := placedContainer(t, pool, f, ContainerReady, 1)
	upstream, attempt := runningOn(t, pool, f, container, 1)
	var dependent []Task
	err := dbtest.DecideDuring(t, pool, func(tx pgx.Tx) error {
		_, err := e.finishAttempts(t.Context(), tx, []AttemptOutcome{{Attempt: attempt, State: AttemptSucceeded, Result: []byte(`1`)}})
		return err
	}, func() (err error) {
		dependent, err = e.Submit(t.Context(), SubmitRequest{
			Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: []TaskInput{dependentInput(upstream)},
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := status(t, pool, dependent[0].ID); s != TaskQueued {
		t.Fatalf("the dependent is %s (%s), want queued", s, failureKind(t, pool, dependent[0].ID))
	}
	if unmet := dbtest.One[int](t, pool, "select unmet_dependencies from tasks where id = $1", uuid.UUID(dependent[0].ID)); unmet != 0 {
		t.Fatalf("the dependent waits for %d tasks, want none", unmet)
	}
}

func TestACallSubmittedDuringADeployRunsTheNewRelease(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, callable)
	next := newVersion(t, pool, f, callable)
	var called []Task
	err := dbtest.DecideDuring(t, pool, activate(t.Context(), next), func() (err error) {
		called, err = e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(1)})
		return err
	})
	if err != nil || called[0].Release != next.release {
		t.Fatalf("a call during a deploy: %+v %v, want it to run the new release", called, err)
	}
}

func TestAPodScaledDuringADeployFollowsTheNewReleasesDisks(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "pod", 60)
	next := newVersion(t, pool, f, `{"disks": [{"name": "root", "size_bytes": 2147483648, "mount_path": "/"}]}`)
	err := dbtest.DecideDuring(t, pool, activate(t.Context(), next), func() error {
		return e.ScalePod(t.Context(), f.workspace, f.workload, 2)
	})
	if apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("scaling a pod to 2 while a release with a disk deploys: %v, want a refusal", err)
	}
}

func TestATaskSubmittedOntoADependentAsItsUpstreamIsCancelledFailsWithIt(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, callable)
	upstream := submit(t, e, f, 1)[0]
	dependent := submitInputs(t, e, f, dependentInput(upstream.ID))[0]
	var last []Task
	err := dbtest.DecideDuring(t, pool, func(tx pgx.Tx) (err error) {
		last, err = e.SubmitInTx(t.Context(), tx, SubmitRequest{
			Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: []TaskInput{dependentInput(dependent.ID)},
		})
		return err
	}, func() error {
		_, err := e.CancelTask(t.Context(), f.workspace, upstream.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := status(t, pool, last[0].ID); s != TaskFailed {
		t.Fatalf("the last task is %s, want it failed with the task it waits for", s)
	}
}
