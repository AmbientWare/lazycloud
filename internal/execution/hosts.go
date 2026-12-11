package execution

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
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
// any attempt, keeping the container, task, attempt lock order. The runs
// pinned to a machine then fail (failStrandedRuns), their tasks requeued by
// the stop included.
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
	if err := e.failStrandedRuns(ctx, tx, id, nil); err != nil {
		return nil, err
	}
	return containers, nil
}

// isRun reports whether a release of version is a run, a working tree or a
// preview, and not a deployment's release. A run pinned to a machine fails
// rather than waits for it; a deployment's calls wait, whoever names the
// release.
func isRun(version *int) bool { return version == nil || *version <= 0 }

// failStrandedRuns fails the queued tasks of the runs pinned to machine host
// that a new run would now be refused for, with that refusal's reason. It
// runs in the transaction that takes the machine out of service: lost,
// removed, or dropped from workspaces, which then names them.
func (e *Execution) failStrandedRuns(ctx context.Context, tx pgx.Tx, host uuid.UUID, workspaces []uuid.UUID) error {
	q := e.queries.WithTx(tx)
	pinned, err := q.QueuedReleasesPinnedToHost(ctx, QueuedReleasesPinnedToHostParams{HostID: host, WorkspaceIds: workspaces})
	if err != nil {
		return fmt.Errorf("list queued work pinned to the host: %w", err)
	}
	for _, release := range pinned {
		if !isRun(release.Version) {
			continue
		}
		var refused *apitypes.Error
		if err := compute.CheckMachineRuns(ctx, tx, release.WorkspaceID, release.Spec); !errors.As(err, &refused) {
			if err != nil {
				return err
			}
			continue
		}
		queued, err := e.lockQueuedWithDependents(ctx, q, release.ReleaseID, math.MaxInt32)
		if err != nil {
			return err
		}
		failure := Failure{Kind: FailureStartFailed, Message: refused.Message}
		if err := e.failQueued(ctx, tx, queued, []uuid.UUID{release.ReleaseID}, failure, cascadeDependents); err != nil {
			return err
		}
	}
	return nil
}

// DrainHostContainers moves the host's starting and ready containers to
// draining in tx: they claim nothing more and the host stops each once its
// running attempts finish. Planning replaces them elsewhere as demand needs.
func (e *Execution) DrainHostContainers(ctx context.Context, tx pgx.Tx, host compute.HostID) error {
	return e.drainHost(ctx, tx, host, nil)
}

// DrainHostWorkspaces drains the host's containers of the given workspaces
// once a machine has stopped serving them, and fails the runs there that
// are pinned to it (failStrandedRuns).
func (e *Execution) DrainHostWorkspaces(ctx context.Context, tx pgx.Tx, host compute.HostID, workspaces []uuid.UUID) error {
	if len(workspaces) == 0 {
		return nil
	}
	if err := e.drainHost(ctx, tx, host, workspaces); err != nil {
		return err
	}
	return e.failStrandedRuns(ctx, tx, uuid.UUID(host), workspaces)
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
