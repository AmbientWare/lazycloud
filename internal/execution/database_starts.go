package execution

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
)

const (
	// DatabaseStopGrace is how long a database's engine gets to shut down
	// cleanly before its container is killed.
	DatabaseStopGrace   = 2 * time.Minute
	databaseDrainMargin = time.Minute
	databaseSteadyAfter = 10 * time.Minute
)

func (e *Execution) clearServedDatabaseStartFailures(ctx context.Context, q *Queries, row LockContainerRow) error {
	if row.ReadyAt == nil {
		return nil
	}
	err := q.ClearServedDatabaseStartFailures(ctx, ClearServedDatabaseStartFailuresParams{
		ContainerID: row.ID, SteadySeconds: databaseSteadyAfter.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("clear a served database's start failures: %w", err)
	}
	return nil
}

// StartHoldKind is why a database's next container is not ready.
type StartHoldKind string

const (
	// HoldHostWait: the container waits for compute to get its host.
	HoldHostWait StartHoldKind = "waiting_for_host"
	// HoldVolumeWait: the container waits for storage to grant its volume.
	HoldVolumeWait StartHoldKind = "waiting_for_volume"
	// HoldVolumeUnavailable: the container waits for a volume that is lost,
	// being deleted or failing.
	HoldVolumeUnavailable StartHoldKind = "volume_unavailable"
	// HoldOldContainer: the container before it was asked to stop and has
	// not within its grace, so it may still hold the volume.
	HoldOldContainer StartHoldKind = "old_container_not_stopping"
	// HoldContainerLimit: planning starts no container while the account
	// runs the most containers its plan allows.
	HoldContainerLimit StartHoldKind = "container_limit"
)

// StartHold is what holds a database's start and since when.
type StartHold struct {
	Kind StartHoldKind
	// Since is zero for HoldContainerLimit, which nothing records.
	Since   time.Time
	Message string
	// Capacity is why compute has no host yet, for HoldHostWait.
	Capacity compute.CapacityWait
}

// DatabaseStartHolds returns, by workload, what holds the start of each
// database those workloads run; a workload nothing holds is absent.
func (e *Execution) DatabaseStartHolds(ctx context.Context, workloads []uuid.UUID) (map[uuid.UUID]StartHold, error) {
	holds := map[uuid.UUID]StartHold{}
	if len(workloads) == 0 {
		return holds, nil
	}
	grace := DatabaseStopGrace + databaseDrainMargin
	overdue, err := e.queries.OverdueDatabaseDrains(ctx, OverdueDatabaseDrainsParams{WorkloadIds: workloads, DrainSeconds: grace.Seconds()})
	if err != nil {
		return nil, fmt.Errorf("read overdue database drains: %w", err)
	}
	for _, row := range overdue {
		holds[row.WorkloadID] = StartHold{
			Kind: HoldOldContainer, Since: row.DrainStartedAt,
			Message: fmt.Sprintf("the previous container has not stopped within %s", grace),
		}
	}
	pending, err := e.queries.DatabaseContainersWaitingForHost(ctx, workloads)
	if err != nil {
		return nil, fmt.Errorf("read database containers waiting for their hosts: %w", err)
	}
	for _, row := range pending {
		if _, held := holds[row.WorkloadID]; !held {
			wait := compute.CapacityWait(row.Wait)
			holds[row.WorkloadID] = StartHold{Kind: HoldHostWait, Since: row.CreatedAt, Message: wait.CustomerMessage(), Capacity: wait}
		}
	}
	waiting, err := e.queries.ContainersWaitingForVolume(ctx, workloads)
	if err != nil {
		return nil, fmt.Errorf("read containers waiting for their volumes: %w", err)
	}
	containers := make([]uuid.UUID, 0, len(waiting))
	for _, row := range waiting {
		if _, held := holds[row.WorkloadID]; !held {
			containers = append(containers, row.ID)
		}
	}
	volumes, err := startingVolumes(ctx, e.queries, containers)
	if err != nil {
		return nil, err
	}
	for _, row := range waiting {
		if _, held := holds[row.WorkloadID]; held {
			continue
		}
		hold := StartHold{Kind: HoldVolumeWait, Since: row.VolumeWaitAt}
		if volume := volumes[row.ID]; volume.unavailable() {
			hold.Kind, hold.Message = HoldVolumeUnavailable, volume.failure()
		}
		holds[row.WorkloadID] = hold
	}
	return holds, e.containerLimitHolds(ctx, workloads, holds)
}

func (e *Execution) containerLimitHolds(ctx context.Context, workloads []uuid.UUID, holds map[uuid.UUID]StartHold) error {
	idle, err := e.queries.DatabaseWorkloadsWithNoContainer(ctx, workloads)
	if err != nil {
		return fmt.Errorf("read databases with no container: %w", err)
	}
	if len(idle) == 0 {
		return nil
	}
	err = pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		refusals := map[uuid.UUID]error{}
		for _, row := range idle {
			refusal, asked := refusals[row.WorkspaceID]
			if !asked {
				_, refusal = billing.Admit(ctx, tx, billing.Request{Workspace: row.WorkspaceID, Cold: true, Database: true})
				refusals[row.WorkspaceID] = refusal
			}
			switch code := apitypes.CodeOf(refusal); {
			case refusal == nil, refusedToWait(refusal):
			case code == apitypes.LimitReached:
				holds[row.WorkloadID] = StartHold{Kind: HoldContainerLimit, Message: refusal.Error()}
			default:
				return refusal
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("read whether databases may start a container: %w", err)
	}
	return nil
}

type volumeStart struct {
	exists bool
	StartingBlockVolumesRow
}

func startingVolumes(ctx context.Context, q *Queries, containers []uuid.UUID) (map[uuid.UUID]volumeStart, error) {
	if len(containers) == 0 {
		return nil, nil
	}
	rows, err := q.StartingBlockVolumes(ctx, containers)
	if err != nil {
		return nil, fmt.Errorf("read the starting containers' block volumes: %w", err)
	}
	out := make(map[uuid.UUID]volumeStart, len(rows))
	for _, row := range rows {
		out[row.ContainerID] = volumeStart{exists: true, StartingBlockVolumesRow: row}
	}
	return out, nil
}

func (v volumeStart) unavailable() bool { return v.Unavailable != "" }

func (v volumeStart) waited() bool { return v.exists && !v.Mounted && !v.unavailable() }

func (v volumeStart) failure() string {
	message := "the database's disk is not available: " + v.Unavailable
	if v.Message != "" {
		message += ": " + v.Message
	}
	return message
}
