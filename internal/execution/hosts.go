package execution

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
)

var _ compute.Containers = (*Execution)(nil)

// StopHostContainers stops every live container on host in tx because the
// host stops serving: removed, reclaimed or gone. Running attempts are
// preempted and retried.
func (e *Execution) StopHostContainers(ctx context.Context, tx pgx.Tx, host compute.HostID, message string) (int, error) {
	containers, err := e.stopHostContainers(ctx, tx, host, message)
	return len(containers), err
}

// stopHostContainers stops every live container on host in tx as host_lost
// and returns them. It locks the containers in id order before finishing
// any attempt, keeping the container, task, attempt lock order. A run
// pinned to a machine never waits for it, so once the machine's containers
// are stopped the queued tasks of the runs pinned to it fail, those
// requeued by the stop included.
func (e *Execution) stopHostContainers(ctx context.Context, tx pgx.Tx, host compute.HostID, message string) ([]uuid.UUID, error) {
	id := uuid.UUID(host)
	q := e.queries.WithTx(tx)
	containers, err := q.LockLiveContainersOnHost(ctx, &id)
	if err != nil {
		return nil, fmt.Errorf("lock live containers: %w", err)
	}
	for _, container := range containers {
		if err := e.containerExited(ctx, tx, ContainerID(container), ContainerExit{Reason: StopHostLost, Message: message}); err != nil {
			return nil, fmt.Errorf("stop container %s: %w", container, err)
		}
	}
	runs, err := q.QueuedRunsPinnedToHost(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list runs pinned to the host: %w", err)
	}
	for _, run := range runs {
		queued, err := e.lockQueuedWithDependents(ctx, q, run.ReleaseID, math.MaxInt32)
		if err != nil {
			return nil, err
		}
		failure := Failure{Kind: FailureStartFailed, Message: compute.MachineOffline(run.Name)}
		if err := e.failQueued(ctx, tx, queued, []uuid.UUID{run.ReleaseID}, failure, cascadeDependents); err != nil {
			return nil, err
		}
	}
	return containers, nil
}

// DrainHostContainers moves the host's starting and ready containers to
// draining in tx: they claim nothing more and the host stops each once its
// running attempts finish. Planning replaces them elsewhere as demand needs.
func (e *Execution) DrainHostContainers(ctx context.Context, tx pgx.Tx, host compute.HostID) error {
	return e.drainHost(ctx, tx, host, nil)
}

// DrainHostWorkspaces drains the host's containers of the given workspaces,
// as when a machine stops serving them.
func (e *Execution) DrainHostWorkspaces(ctx context.Context, tx pgx.Tx, host compute.HostID, workspaces []uuid.UUID) error {
	if len(workspaces) == 0 {
		return nil
	}
	return e.drainHost(ctx, tx, host, workspaces)
}

func (e *Execution) drainHost(ctx context.Context, tx pgx.Tx, host compute.HostID, workspaces []uuid.UUID) error {
	drained, err := e.queries.WithTx(tx).DrainContainersOnHost(ctx, DrainContainersOnHostParams{
		HostID: new(uuid.UUID(host)), WorkspaceIds: workspaces,
	})
	if err != nil {
		return fmt.Errorf("drain containers: %w", err)
	}
	if len(drained) == 0 {
		return nil
	}
	if err := database.Notify(ctx, tx, database.ChannelHost, host.String()); err != nil {
		return err
	}
	for _, c := range drained {
		channel, id := database.ChannelExecution, ""
		switch {
		case c.ReleaseID != nil:
			id = c.ReleaseID.String()
		case c.ImageBuildID != nil:
			channel, id = database.ChannelImageBuild, c.ImageBuildID.String()
		}
		if err := database.Notify(ctx, tx, channel, id); err != nil {
			return err
		}
	}
	return nil
}

// WakeReleasesOnHosts wakes planning for the releases whose containers on
// hosts could move to Spot, as when a host starts or stops handing
// Spot-tolerant work back.
func (e *Execution) WakeReleasesOnHosts(ctx context.Context, tx pgx.Tx, hosts []uuid.UUID) error {
	if len(hosts) == 0 {
		return nil
	}
	releases, err := e.queries.WithTx(tx).MovableReleasesOnHosts(ctx, hosts)
	if err != nil {
		return fmt.Errorf("read releases on hosts: %w", err)
	}
	return database.NotifyAll(ctx, tx, database.ChannelExecution, uuidStrings(releases))
}

// EvictContainers stops CPU containers packed on a fleet GPU host in tx, so
// GPU work takes their room at once. Their running attempts are preempted
// and retried. It stops them in id order.
func (e *Execution) EvictContainers(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	for _, id := range slices.SortedFunc(slices.Values(ids), compareUUID) {
		if err := e.containerExited(ctx, tx, ContainerID(id), ContainerExit{
			Reason: StopRequested, Message: "evicted for GPU work", Preempted: true,
		}); err != nil {
			return fmt.Errorf("evict container %s: %w", id, err)
		}
	}
	return nil
}

// StoppedAmong returns the containers of ids that are stopped. A host
// session asks about the containers its host still runs, so a stop decided
// elsewhere reaches the host.
func (e *Execution) StoppedAmong(ctx context.Context, ids []ContainerID) ([]ContainerID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := e.queries.StoppedContainersAmong(ctx, database.IDs[uuid.UUID](ids))
	if err != nil {
		return nil, fmt.Errorf("read stopped containers: %w", err)
	}
	return database.IDs[ContainerID](rows), nil
}
