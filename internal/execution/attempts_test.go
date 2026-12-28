package execution

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type attemptFixture struct {
	workspace identity.WorkspaceID
	task      TaskID
	attempt   AttemptID
	host      compute.HostID
	container ContainerID
}

func runningAttempt(t *testing.T, pool *pgxpool.Pool, spec string, maxAttempts int) attemptFixture {
	t.Helper()
	f := deployedFunction(t, pool, spec)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	task, attempt := runningOn(t, pool, f, container, maxAttempts)
	return attemptFixture{workspace: f.workspace, task: task, attempt: attempt, host: host, container: container}
}

func finish(t *testing.T, e *Execution, f attemptFixture, state AttemptState, failure *Failure) {
	t.Helper()
	outcome := AttemptOutcome{Attempt: f.attempt, State: state, Failure: failure}
	if state == AttemptSucceeded {
		outcome.Result = []byte("1")
	}
	if err := e.CompleteAttempts(t.Context(), f.host, []Completion{{Container: f.container, Outcome: outcome}})[0]; err != nil {
		t.Fatal(err)
	}
}

// A failed attempt requeues its task, after the policy's delay, while the
// policy has attempts left and retries that kind of failure. A load error,
// or a failure retry_on leaves out, fails the task at once. A slot that
// crashed is a user error.
func TestFailedAttemptsRetryByPolicy(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	userError := &Failure{Kind: FailureUserError, Type: "ValueError", Message: "bad"}
	crash := CrashFailure("")
	const (
		delayed   = `{"retry_policy": {"max_attempts": 2, "delay_seconds": 30}}`
		onTimeout = `{"retry_policy": {"max_attempts": 3, "retry_on": ["timeout"]}}`
	)
	for _, c := range []struct {
		name        string
		spec        string
		maxAttempts int
		state       AttemptState
		failure     *Failure
		want        TaskStatus
	}{
		{"a user error with attempts left", delayed, 2, AttemptFailed, userError, TaskQueued},
		{"a user error on the last attempt", delayed, 1, AttemptFailed, userError, TaskFailed},
		{"a crashed slot with attempts left", delayed, 2, AttemptFailed, &crash, TaskQueued},
		{"a timeout retry_on names", onTimeout, 3, AttemptTimedOut, &Failure{Kind: FailureTimeout, Message: "ran past 60s"}, TaskQueued},
		{"a user error retry_on leaves out", onTimeout, 3, AttemptFailed, userError, TaskFailed},
		{"arguments the handler never accepts", delayed, 2, AttemptFailed, &Failure{Kind: FailureUserError, Type: "InvalidInputError", Message: "name is missing", Final: true}, TaskFailed},
		{"a load error", `{"retry_policy": {"max_attempts": 5}}`, 5, AttemptFailed, &Failure{Kind: FailureLoadError, Message: "no module"}, TaskFailed},
	} {
		f := runningAttempt(t, pool, c.spec, c.maxAttempts)
		finish(t, e, f, c.state, c.failure)
		var status string
		var kind *string
		var waits bool
		if err := pool.QueryRow(t.Context(), `
select t.status, t.failure->>'kind', t.available_at >= a.finished_at + interval '30 seconds'
from tasks t join attempts a on a.task_id = t.id where t.id = $1`, uuid.UUID(f.task)).
			Scan(&status, &kind, &waits); err != nil {
			t.Fatal(err)
		}
		switch {
		case status != string(c.want):
			t.Errorf("%s: task %s, want %s", c.name, status, c.want)
		case c.want == TaskFailed && (kind == nil || *kind != string(c.failure.Kind)):
			t.Errorf("%s: failed with %v, want %s", c.name, kind, c.failure.Kind)
		case c.want == TaskQueued && c.spec == delayed && !waits:
			t.Errorf("%s: requeued before the retry delay", c.name)
		}
	}
}
