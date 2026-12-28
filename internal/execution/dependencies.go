package execution

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database"
)

// MaxDependentInputBytes caps a task's input plus the upstream results it
// receives, so one attempt stays within the container link's message limit.
const MaxDependentInputBytes = 48 << 20

func dependenciesTooLarge() Failure {
	return Failure{
		Kind:    FailureDependencyFailed,
		Type:    "DependenciesTooLarge",
		Message: fmt.Sprintf("the input and upstream results exceed %d MiB", MaxDependentInputBytes>>20),
	}
}

// MaxDependencies caps the upstream tasks one input may name.
const MaxDependencies = 100

type upstreamOutcome bool

const (
	upstreamSucceeded    upstreamOutcome = true
	upstreamUnsuccessful upstreamOutcome = false
)

type dependentCascade bool

const (
	cascadeDependents dependentCascade = true
	dependentsCovered dependentCascade = false
)

func (e *Execution) resolveDependents(ctx context.Context, tx pgx.Tx, upstream []uuid.UUID, outcome upstreamOutcome) error {
	if len(upstream) == 0 {
		return nil
	}
	q := e.queries.WithTx(tx)
	if outcome == upstreamUnsuccessful {
		return e.failDependents(ctx, tx, upstream)
	}

	dependents, err := q.LockQueuedDependents(ctx, upstream)
	if err != nil {
		return fmt.Errorf("lock dependents: %w", err)
	}
	if len(dependents) == 0 {
		return nil
	}
	rows, err := q.SatisfyDependencies(ctx, SatisfyDependenciesParams{Upstream: upstream, Dependents: dependents})
	if err != nil {
		return fmt.Errorf("satisfy dependencies: %w", err)
	}
	var tooLarge, tooLargeReleases []uuid.UUID
	var ready []string
	for _, row := range rows {
		if row.UnmetDependencies > 0 {
			continue
		}
		if row.InputBytes > MaxDependentInputBytes {
			tooLarge = append(tooLarge, row.ID)
			tooLargeReleases = append(tooLargeReleases, row.ReleaseID)
			continue
		}
		ready = append(ready, row.ReleaseID.String())
	}
	if len(tooLarge) > 0 {
		if err := e.failQueued(ctx, tx, tooLarge, tooLargeReleases, dependenciesTooLarge(), cascadeDependents); err != nil {
			return err
		}
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelClaim, ready); err != nil {
		return err
	}
	return database.NotifyAll(ctx, tx, database.ChannelExecution, ready)
}

// failDependents fails every queued task that waits on upstream, directly or
// through others. A task submitted onto one of them commits before its lock is
// had here, and shows only to a statement that begins after, so the search
// repeats until it finds none.
func (e *Execution) failDependents(ctx context.Context, tx pgx.Tx, upstream []uuid.UUID) error {
	message := "an upstream task failed or was cancelled"
	if len(upstream) == 1 {
		message = fmt.Sprintf("upstream task %s failed or was cancelled", upstream[0])
	}
	for {
		closure, err := e.queries.WithTx(tx).LockDependentClosure(ctx, upstream)
		if err != nil {
			return fmt.Errorf("lock dependents: %w", err)
		}
		if len(closure) == 0 {
			return nil
		}
		ids := make([]uuid.UUID, len(closure))
		releases := make([]uuid.UUID, len(closure))
		for n, row := range closure {
			ids[n], releases[n] = row.ID, row.ReleaseID
		}
		if err := e.failQueued(ctx, tx, ids, releases, Failure{Kind: FailureDependencyFailed, Message: message}, dependentsCovered); err != nil {
			return err
		}
	}
}

func (e *Execution) failQueued(ctx context.Context, tx pgx.Tx, ids, releases []uuid.UUID, failure Failure, cascade dependentCascade) error {
	encoded, err := json.Marshal(failure)
	if err != nil {
		return fmt.Errorf("encode failure: %w", err)
	}
	if err := e.queries.WithTx(tx).FailTasks(ctx, FailTasksParams{Ids: ids, Failure: encoded}); err != nil {
		return fmt.Errorf("fail tasks: %w", err)
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelExecution, uuidStrings(releases)); err != nil {
		return err
	}
	return e.finishTasks(ctx, tx, CallbackFailed, ids, cascade)
}

func (e *Execution) finishTasks(ctx context.Context, tx pgx.Tx, event CallbackEvent, ids []uuid.UUID, cascade dependentCascade) error {
	if len(ids) == 0 {
		return nil
	}
	if err := recordCallbacks(ctx, tx, event, ids, nil); err != nil {
		return err
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelTask, uuidStrings(ids)); err != nil {
		return err
	}
	if err := notifyFinished(ctx, tx, ids); err != nil {
		return err
	}
	if cascade == dependentsCovered {
		return nil
	}
	return e.resolveDependents(ctx, tx, ids, upstreamUnsuccessful)
}

func (e *Execution) lockQueuedWithDependents(ctx context.Context, q *Queries, release uuid.UUID, limit int32) ([]uuid.UUID, error) {
	rows, err := q.LockQueuedWithDependents(ctx, LockQueuedWithDependentsParams{ReleaseID: release, BatchSize: limit})
	if err != nil {
		return nil, fmt.Errorf("lock queued tasks: %w", err)
	}
	var own []uuid.UUID
	for _, row := range rows {
		if row.InRelease {
			own = append(own, row.ID)
		}
	}
	return own, nil
}

func notifyFinished(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	return database.NotifyAll(ctx, tx, database.ChannelTaskFinished, uuidStrings(ids))
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for n, id := range ids {
		out[n] = id.String()
	}
	return out
}
