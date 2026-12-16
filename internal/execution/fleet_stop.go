package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	fleetStopBatch  = 100
	fleetStopReason = "LazyCloud was paused"
)

// StopFleetWork stops what runs or waits on the platform fleet, databases
// aside, until the platform resumes, and returns how many containers it stopped. Interrupted tasks queue
// again as a preemption does and run once the platform resumes. A container
// that cannot be stopped does not keep the rest running.
func (e *Execution) StopFleetWork(ctx context.Context) (int, error) {
	cause := stopCause{exit: fleetStopReason, attempt: Failure{Kind: FailurePreempted, Message: fleetStopReason}, platform: true}
	stopped, after := 0, uuid.Nil
	var failed error
	for {
		ids, err := e.queries.FleetWorkToStop(ctx, FleetWorkToStopParams{AfterID: after, RowLimit: fleetStopBatch})
		if err != nil {
			return stopped, errors.Join(failed, fmt.Errorf("list the platform fleet's containers: %w", err))
		}
		for _, id := range ids {
			err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
				q := e.queries.WithTx(tx)
				if _, err := q.HoldFleetStopped(ctx); err != nil {
					return fmt.Errorf("hold the stop: %w", err)
				}
				row, err := q.LockContainer(ctx, id)
				if err != nil {
					return fmt.Errorf("lock container: %w", err)
				}
				return e.stopLocked(ctx, tx, lockedContainer{
					id: ContainerID(id), state: ContainerState(row.State), host: row.HostID, release: row.ReleaseID, build: row.ImageBuildID,
				}, cause)
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return stopped, failed
			}
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("stop container %s: %w", id, err))
				continue
			}
			stopped++
		}
		if len(ids) < fleetStopBatch {
			return stopped, failed
		}
		after = ids[len(ids)-1]
	}
}
