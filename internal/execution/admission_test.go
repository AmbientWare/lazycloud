package execution

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestSubmitEnforcesMaxPendingUnderConcurrency(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)

	const submitters = 8
	var wg sync.WaitGroup
	accepted := make(chan int, submitters)
	for range submitters {
		wg.Go(func() {
			tasks, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(3)})
			switch {
			case err == nil:
				accepted <- len(tasks)
			case apitypes.CodeOf(err) == apitypes.TooManyPendingTasks:
			default:
				t.Errorf("submit: %v", err)
			}
		})
	}
	wg.Wait()
	close(accepted)
	total := 0
	for n := range accepted {
		total += n
	}
	queued := dbtest.One[int](t, pool, "select count(*) from tasks where status = 'queued'")
	if total != 9 || queued != 9 {
		t.Fatalf("accepted %d tasks, %d queued; want 9", total, queued)
	}
}

func TestSubmitBatchIsOneTransactionInInputOrder(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 1000, "retry_policy": {"max_attempts": 3}}`)

	inputs := make([]TaskInput, 1000)
	for i := range inputs {
		inputs[i] = TaskInput{Arguments: fmt.Appendf(nil, `{"args": [%d], "kwargs": {}}`, i)}
	}
	tasks, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: inputs})
	if err != nil {
		t.Fatal(err)
	}
	var xacts, maxAttempts int
	if err := pool.QueryRow(t.Context(), `
select count(distinct xmin::text), max(max_attempts) from tasks`).Scan(&xacts, &maxAttempts); err != nil {
		t.Fatal(err)
	}
	if xacts != 1 || maxAttempts != 3 {
		t.Fatalf("tasks from %d transactions, max_attempts %d; want one transaction and 3", xacts, maxAttempts)
	}
	stored := dbtest.One[[][]byte](t, pool, `
select array_agg(i.data order by returned.n) from unnest($1::uuid[]) with ordinality returned(id, n) join task_inputs i on i.task_id = returned.id`,
		database.IDs[uuid.UUID](taskIDs(tasks)))
	if !slices.EqualFunc(stored, inputs, func(data []byte, in TaskInput) bool { return string(data) == string(in.Arguments) }) {
		t.Fatalf("%d tasks returned out of the order of their %d inputs", len(stored), len(inputs))
	}
}
