package execution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

type batchFixture struct {
	host       compute.HostID
	container  ContainerID
	tasks      []uuid.UUID
	attempts   []AttemptID
	otherHosts AttemptID
}

func runningBatch(t *testing.T, pool *pgxpool.Pool, spec string, n int) batchFixture {
	t.Helper()
	f := deployedFunction(t, pool, spec)
	b := batchFixture{}
	b.host, b.container = placedContainer(t, pool, f, ContainerReady, n)
	_, other := placedContainer(t, pool, f, ContainerReady, 1)
	for range n {
		task, attempt := runningOn(t, pool, f, b.container, 2)
		b.tasks, b.attempts = append(b.tasks, uuid.UUID(task)), append(b.attempts, attempt)
	}
	_, b.otherHosts = runningOn(t, pool, f, other, 2)
	return b
}

func completeBatch(t *testing.T, e *Execution, f batchFixture) {
	t.Helper()
	var batch []Completion
	for i, attempt := range f.attempts {
		o := AttemptOutcome{Attempt: attempt, State: AttemptSucceeded, Result: &Payload{Encoding: EncodingJSON, Data: []byte(`1`)}}
		if i == 0 {
			o = AttemptOutcome{Attempt: attempt, State: AttemptFailed, Failure: &Failure{Kind: FailureUserError, Message: "bad"}}
		}
		batch = append(batch, Completion{Container: f.container, Outcome: o})
	}
	mid := len(batch) / 2
	stale := []Completion{
		{Container: f.container, Outcome: AttemptOutcome{Attempt: f.otherHosts, State: AttemptSucceeded, Result: &Payload{Encoding: EncodingJSON, Data: []byte(`2`)}}},
		batch[1],
	}
	batch = append(batch[:mid], append(stale, batch[mid:]...)...)
	for i, err := range e.CompleteAttempts(t.Context(), f.host, batch) {
		isStale := i == mid || i == mid+1
		if isStale != errors.Is(err, ErrStaleAttempt) || (!isStale && err != nil) {
			t.Fatalf("completion %d of %d: %v, stale %v", i, len(batch), err, isStale)
		}
	}
}

// A batch of completions succeeds or retries the host's running attempts
// and rejects the stale ones, waking every finished task's waiters, in as
// many statements and notifications at 50 completions as at 5.
func TestABatchRejectsItsStaleCompletionsAndCommitsTheRest(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e, counter := countedExecution(t, pool)
	spec := `{"retry_policy": {"max_attempts": 2}}`
	small, large := runningBatch(t, pool, spec, 5), runningBatch(t, pool, spec, 50)
	taskNotes := notifications(t, pool, database.ChannelTask)

	completeBatch(t, e, small)
	smallStatements, smallNotes := counter.take(), taskNotes()
	completeBatch(t, e, large)
	largeStatements, largeNotes := counter.take(), taskNotes()
	if largeStatements > smallStatements || len(largeNotes) > len(smallNotes) {
		t.Fatalf("50 completions took %d statements and %d notifications, 5 took %d and %d",
			largeStatements, len(largeNotes), smallStatements, len(smallNotes))
	}

	n := len(large.tasks)
	var succeeded, results, requeued, otherRunning int
	err := pool.QueryRow(t.Context(), `
select count(*) filter (where t.status = 'succeeded'),
       count(r.task_id),
       count(*) filter (where t.status = 'queued' and t.current_attempt_id is null),
       (select count(*) from attempts where id = $2 and state = 'running')
from tasks t left join task_results r on r.task_id = t.id
where t.id = any($1)`, large.tasks, uuid.UUID(large.otherHosts)).Scan(&succeeded, &results, &requeued, &otherRunning)
	if err != nil {
		t.Fatal(err)
	}
	if succeeded != n-1 || results != n-1 || requeued != 1 || otherRunning != 1 {
		t.Fatalf("succeeded %d with %d results, requeued %d, other host's attempt running %d; want %d, %d, 1, 1",
			succeeded, results, requeued, otherRunning, n-1, n-1)
	}
	woken := map[string]bool{}
	for _, payload := range largeNotes {
		for id := range strings.SplitSeq(payload, "\n") {
			woken[id] = true
		}
	}
	for _, task := range large.tasks {
		if !woken[task.String()] {
			t.Fatalf("task %s finished without waking its waiters", task)
		}
	}
}

func TestACompletionThatFailsItsWriteLeavesTheOthersWritten(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := runningBatch(t, pool, `{}`, 3)
	batch := make([]Completion, len(f.attempts))
	for i, attempt := range f.attempts {
		encoding := EncodingJSON
		if i == 1 {
			encoding = "bogus"
		}
		batch[i] = Completion{Container: f.container, Outcome: AttemptOutcome{
			Attempt: attempt, State: AttemptSucceeded, Result: &Payload{Encoding: encoding, Data: []byte(`1`)},
		}}
	}
	errs := e.CompleteAttempts(t.Context(), f.host, batch)
	if errs[0] != nil || errs[1] == nil || errors.Is(errs[1], ErrStaleAttempt) || errs[2] != nil {
		t.Fatalf("errors %v, want only the second to fail its write", errs)
	}
	for i, task := range f.tasks {
		want := TaskSucceeded
		if i == 1 {
			want = TaskRunning
		}
		if got := status(t, pool, TaskID(task)); got != want {
			t.Fatalf("task %d is %s, want %s", i, got, want)
		}
	}
}

func TestBatchesSharingDependentsDoNotDeadlock(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := runningBatch(t, pool, `{}`, 4)
	ctx := t.Context()
	var x, y uuid.UUID
	err := pool.QueryRow(ctx, `
with up as (select * from tasks where id = any($1)),
     dep as (insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, unmet_dependencies)
             select workspace_id, workload_id, release_id, 'queued', 0, 1, 2 from up limit 2 returning id),
     pair as (select id, row_number() over (order by id) n from dep),
     ins as (insert into task_inputs (task_id, encoding, data) select id, 'json', '1' from dep),
     edges as (insert into task_dependencies (task_id, depends_on)
               select pair.id, u from pair, unnest(case when pair.n = 1 then array[$2::uuid, $5::uuid] else array[$4::uuid, $3::uuid] end) u)
select (select id from pair where n = 1), (select id from pair where n = 2)`,
		f.tasks, f.tasks[0], f.tasks[1], f.tasks[2], f.tasks[3]).Scan(&x, &y)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "update tasks set max_attempts = 1 where id = any($1)", f.tasks); err != nil {
		t.Fatal(err)
	}
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := hold.Exec(ctx, "select 1 from tasks where id = $1 for update", x); err != nil {
		t.Fatal(err)
	}
	finishPair := func(succeeds, fails int) error {
		return pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			_, err := e.finishAttempts(ctx, tx, []AttemptOutcome{
				{Attempt: f.attempts[succeeds], State: AttemptSucceeded, Result: &Payload{Encoding: EncodingJSON, Data: []byte(`1`)}},
				{Attempt: f.attempts[fails], State: AttemptFailed, Failure: &Failure{Kind: FailureUserError, Message: "bad"}},
			})
			return err
		})
	}
	errs := make(chan error, 2)
	go func() { errs <- finishPair(0, 1) }()
	dbtest.WaitForLockWaits(t, pool, 1)
	go func() { errs <- finishPair(2, 3) }()
	dbtest.WaitForLockWaits(t, pool, 2)
	if err := hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("finish a batch: %v", err)
		}
	}
	for _, dependent := range []uuid.UUID{x, y} {
		if s, kind := status(t, pool, TaskID(dependent)), failureKind(t, pool, TaskID(dependent)); s != TaskFailed || kind != FailureDependencyFailed {
			t.Fatalf("dependent is %s with failure %q, want failed by its upstream", s, kind)
		}
	}
}
