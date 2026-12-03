package hostsession_test

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func (h *harness) runningAttempts(host compute.HostID, n int) (execution.ContainerID, []string) {
	h.t.Helper()
	ctx := h.t.Context()
	_, container := h.startingContainer(host)
	rows, err := h.pool.Query(ctx, `
with ctr as (update containers set state = 'ready', ready_at = now(), slots = $2 where id = $1 returning id, workspace_id, release_id),
     task as (insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, started_at)
              select ctr.workspace_id, r.workload_id, ctr.release_id, 'running', 1, 1, now()
              from ctr join releases r on r.id = ctr.release_id, generate_series(1, $2)
              returning id),
     att as (insert into attempts (task_id, number, container_id, state, deadline_at)
             select task.id, 1, ctr.id, 'running', now() + interval '1 hour' from task, ctr
             returning id)
select id::text from att`, uuid.UUID(container), n)
	if err != nil {
		h.t.Fatal(err)
	}
	attempts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, "update tasks t set current_attempt_id = a.id from attempts a where a.task_id = t.id and a.container_id = $1",
		uuid.UUID(container)); err != nil {
		h.t.Fatal(err)
	}
	return container, attempts
}

func completeRequest(container execution.ContainerID, attempt string) *hostproto.CompleteTaskRequest {
	return &hostproto.CompleteTaskRequest{
		ContainerId: container.String(), AttemptId: attempt,
		Outcome: &hostproto.CompleteTaskRequest_Success{Success: &hostproto.TaskSuccess{
			Encoding: hostproto.PayloadEncoding_PAYLOAD_ENCODING_JSON, Result: []byte("1"),
		}},
	}
}

func TestABurstOfCompletionsIsWrittenAndAStaleOneFailsAlone(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	const n = 60
	container, attempts := h.runningAttempts(host, n)

	hold, err := h.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := hold.Exec(t.Context(), "select 1 from tasks t join attempts a on a.task_id = t.id where a.id = $1 for update of t", attempts[0]); err != nil {
		t.Fatal(err)
	}
	errs := make([]error, n+1)
	var calls sync.WaitGroup
	calls.Go(func() { _, errs[0] = h.client.CompleteTask(ctx, completeRequest(container, attempts[0])) })
	dbtest.WaitForLockWaits(t, h.pool, 1)
	for i := 1; i <= n; i++ {
		attempt := uuid.NewString()
		if i < n {
			attempt = attempts[i]
		}
		calls.Go(func() { _, errs[i] = h.client.CompleteTask(ctx, completeRequest(container, attempt)) })
	}
	if err := hold.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls.Wait()

	for i, err := range errs {
		if i == n {
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("stale attempt: got %v, want FailedPrecondition", err)
			}
		} else if err != nil {
			t.Fatalf("completion %d: %v", i, err)
		}
	}
	succeeded := dbtest.One[int](t, h.pool, `select count(*) from attempts a join tasks t on t.id = a.task_id
where a.container_id = $1 and a.state = 'succeeded' and t.status = 'succeeded'`, uuid.UUID(container))
	if succeeded != n {
		t.Fatalf("%d attempts succeeded, want %d", succeeded, n)
	}
}
