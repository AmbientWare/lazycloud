package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// CancelTask cancels a queued or running task and returns it. A queued task
// is cancelled at once. A running task and its attempt are cancelled in one
// transaction, and the host is woken to kill the slot; the attempt's late
// completion is then stale. Cancelling a finished task changes nothing.
// Tasks waiting on this one fail.
func (e *Execution) CancelTask(ctx context.Context, workspace identity.WorkspaceID, id TaskID) (Task, error) {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		_, err := e.cancelTask(ctx, tx, &workspace, id)
		return err
	})
	if err != nil {
		return Task{}, fmt.Errorf("cancel task: %w", err)
	}
	return e.readTask(ctx, workspace, id)
}

func (e *Execution) cancelTask(ctx context.Context, tx pgx.Tx, workspace *identity.WorkspaceID, id TaskID) (bool, error) {
	q := e.queries.WithTx(tx)
	params := LockTaskForCancelParams{ID: uuid.UUID(id)}
	if workspace != nil {
		ws := uuid.UUID(*workspace)
		params.WorkspaceID = &ws
	}
	task, err := q.LockTaskForCancel(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, apitypes.Missing(ErrNotFound, "task %s", id)
	}
	if err != nil {
		return false, fmt.Errorf("lock task: %w", err)
	}
	status := TaskStatus(task.Status)
	if status.Terminal() {
		return false, nil
	}
	if err := q.CancelTask(ctx, task.ID); err != nil {
		return false, fmt.Errorf("cancel task: %w", err)
	}
	var attempts []uuid.UUID
	var host *uuid.UUID
	if status == TaskRunning && task.CurrentAttemptID != nil {
		attempts = []uuid.UUID{*task.CurrentAttemptID}
		if host, err = q.AttemptHost(ctx, *task.CurrentAttemptID); err != nil {
			return false, fmt.Errorf("read attempt host: %w", err)
		}
	}
	if err := e.cancelAttemptsThenDependents(ctx, tx, attempts, []uuid.UUID{task.ID}); err != nil {
		return false, err
	}
	return true, e.notifyStopped(ctx, tx, host, &task.ReleaseID, nil)
}

func (e *Execution) cancelAttemptsThenDependents(ctx context.Context, tx pgx.Tx, attempts, tasks []uuid.UUID) error {
	outcomes := make([]AttemptOutcome, len(attempts))
	for n, attempt := range attempts {
		outcomes[n] = AttemptOutcome{Attempt: AttemptID(attempt), State: AttemptCancelled}
	}
	if _, err := e.finishAttempts(ctx, tx, outcomes); err != nil {
		return err
	}
	return e.finishTasks(ctx, tx, CallbackCancelled, tasks, cascadeDependents)
}

type CancelResult struct {
	Cancelled []TaskID
	// Skipped were already finished or are not in the workspace.
	Skipped []TaskID
}

// CancelTasks cancels each queued or running task of ids, each in its own
// transaction so one failure keeps the others' outcomes.
func (e *Execution) CancelTasks(ctx context.Context, workspace identity.WorkspaceID, ids []TaskID) (CancelResult, error) {
	result := CancelResult{Cancelled: []TaskID{}, Skipped: []TaskID{}}
	for _, id := range ids {
		var cancelled bool
		err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			var err error
			cancelled, err = e.cancelTask(ctx, tx, &workspace, id)
			return err
		})
		switch {
		case err == nil && cancelled:
			result.Cancelled = append(result.Cancelled, id)
		case err == nil, errors.Is(err, ErrNotFound):
			result.Skipped = append(result.Skipped, id)
		default:
			return result, fmt.Errorf("cancel task %s: %w", id, err)
		}
	}
	return result, nil
}
