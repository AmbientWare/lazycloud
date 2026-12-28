package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	// SnapshotDeadline bounds how long a host may take to store a snapshot.
	SnapshotDeadline = 45 * time.Minute
	// PublishDeadline bounds how long a host may take to publish a
	// filesystem image.
	PublishDeadline = time.Hour
)

// Snapshot is a memory snapshot.
type Snapshot struct {
	ID        uuid.UUID
	Container *uuid.UUID
	Release   uuid.UUID
	Workspace identity.WorkspaceID
	Automatic bool
	State     apitypes.MemorySnapshotState
	Failure   *string
	SizeBytes *int64
	SHA256    *string
	CreatedAt time.Time
}

// UnsupportedError means a host cannot do what was asked, such as a memory
// snapshot on a host that said it cannot checkpoint.
type UnsupportedError struct{ Reason string }

const hostCannotCheckpoint = "memory snapshots are not available on the machine this container runs on"

func (e *UnsupportedError) Error() string { return e.Reason }

// CreateSnapshot records a pending snapshot of a ready container and wakes
// its host, which takes it.
func (e *Execution) CreateSnapshot(ctx context.Context, caller Caller, workspace identity.WorkspaceID, container ContainerID, id *uuid.UUID) (Snapshot, error) {
	var snapshot uuid.UUID
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		if err := admitCaller(ctx, q, caller, workspace, container); err != nil {
			return err
		}
		row, err := q.LockSnapshotSource(ctx, LockSnapshotSourceParams{
			ID: uuid.UUID(container), WorkspaceID: uuid.UUID(workspace),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock container: %w", err)
		}
		if ContainerState(row.State) != ContainerReady || row.HostID == nil {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "only a running container can be snapshotted"}
		}
		spec := row.Spec
		if DockerEnabled(spec) {
			return apitypes.Invalid("a container with docker cannot be snapshotted: %s", DockerNotCheckpointable)
		}
		if !Checkpointable(apitypes.WorkloadKind(row.Kind), ContainerPurpose(row.Purpose), spec) {
			return apitypes.Invalid("only pods, sandboxes and devboxes, and endpoints and web apps with checkpoint set, can be snapshotted")
		}
		if said := row.HostCheckpoints; said != nil && !*said {
			return &UnsupportedError{Reason: hostCannotCheckpoint}
		}
		inserted, err := q.InsertSnapshot(ctx, InsertSnapshotParams{
			ID: id, WorkspaceID: uuid.UUID(workspace), ReleaseID: row.ReleaseID, ContainerID: &row.ID, Traceparent: telemetry.StoredTraceParent(ctx),
		})
		if database.IsUniqueViolation(err) {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "a snapshot with that id exists"}
		}
		if err != nil {
			return fmt.Errorf("insert snapshot: %w", err)
		}
		snapshot = inserted.ID
		return database.Notify(ctx, tx, database.ChannelHost, row.HostID.String())
	})
	if err != nil {
		return Snapshot{}, fmt.Errorf("snapshot container %s: %w", container, err)
	}
	return e.Snapshot(ctx, snapshot)
}

// Snapshot reads a snapshot by id.
func (e *Execution) Snapshot(ctx context.Context, id uuid.UUID) (Snapshot, error) {
	row, err := e.queries.SnapshotView(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrNotFound
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read snapshot: %w", err)
	}
	return Snapshot{
		ID: row.ID, Container: row.ContainerID, Release: row.ReleaseID, Workspace: identity.WorkspaceID(row.WorkspaceID),
		Automatic: row.Automatic, State: apitypes.MemorySnapshotState(row.State), Failure: row.Failure,
		SizeBytes: row.SizeBytes, SHA256: row.Sha256, CreatedAt: row.CreatedAt,
	}, nil
}

// WaitSnapshot waits until the snapshot is no longer pending or ctx ends.
func (e *Execution) WaitSnapshot(ctx context.Context, listener *database.Listener, id uuid.UUID) (Snapshot, error) {
	return waitContainerOp(ctx, listener, id, "snapshot", func() (Snapshot, bool, error) {
		s, err := e.Snapshot(ctx, id)
		return s, s.State != apitypes.MemorySnapshotStatePending, err
	})
}

func waitContainerOp[T any](ctx context.Context, listener *database.Listener, id uuid.UUID, what string, read func() (T, bool, error)) (T, error) {
	result, done, err := rereadOnWake(ctx, listener, database.ChannelContainerOp, []string{id.String()}, nil,
		func() (reading[T], error) {
			result, done, err := read()
			return reading[T]{result: result, done: done, recheckAt: new(time.Now().Add(5 * time.Second))}, err
		})
	if err == nil && !done {
		err = fmt.Errorf("wait for %s: %w", what, ctx.Err())
	}
	return result, err
}

// DockerNotCheckpointable is why a container with a Docker daemon is never
// snapshotted: the checkpoint fails on the bridges the daemon keeps in the
// sandbox's network.
const DockerNotCheckpointable = "the sandbox cannot save the network of a Docker daemon"

// DockerEnabled reports whether the workload's containers run a Docker
// daemon.
func DockerEnabled(spec apitypes.WorkloadSpec) bool {
	return spec.DockerEnabled != nil && *spec.DockerEnabled
}

// Checkpointable says whether a container may be snapshotted, and so
// whether its host prepares it to be: pods, sandboxes and devboxes, and
// functions with checkpoints. A shell container and one with a Docker
// daemon never are.
func Checkpointable(kind apitypes.WorkloadKind, purpose ContainerPurpose, spec apitypes.WorkloadSpec) bool {
	if purpose == PurposeShell || DockerEnabled(spec) || (spec.Pod != nil && spec.Pod.Kind == apitypes.PodKindDatabase) {
		return false
	}
	return kind == apitypes.WorkloadKindPod || kind == apitypes.WorkloadKindSandbox || spec.Checkpoint != nil
}

// SnapshotOutcome is a host's report on a snapshot.
type SnapshotOutcome struct {
	Snapshot  uuid.UUID
	Container ContainerID
	SizeBytes int64
	SHA256    string
	Failure   string
}

// ErrStaleSnapshot means the report is for a snapshot that already ended or
// a container the host does not hold.
var ErrStaleSnapshot = errors.New("the snapshot is not pending on this host")

// CompleteSnapshot records the host's outcome once.
func (e *Execution) CompleteSnapshot(ctx context.Context, host compute.HostID, out SnapshotOutcome) error {
	params := FinishSnapshotParams{ID: out.Snapshot, ContainerID: uuid.UUID(out.Container), HostID: host.Ref()}
	switch {
	case out.Failure != "":
		params.State = string(apitypes.MemorySnapshotStateFailed)
		params.Failure = &out.Failure
	default:
		params.State = string(apitypes.MemorySnapshotStateAvailable)
		params.SizeBytes, params.Sha256 = &out.SizeBytes, &out.SHA256
	}
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if _, err := e.queries.WithTx(tx).FinishSnapshot(ctx, params); errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleSnapshot
		} else if err != nil {
			return fmt.Errorf("finish snapshot: %w", err)
		}
		return database.Notify(ctx, tx, database.ChannelContainerOp, out.Snapshot.String())
	})
	if err != nil {
		return fmt.Errorf("container operation: %w", err)
	}
	return nil
}

// SnapshotFailure maps a failed snapshot to the error its requester sees.
func SnapshotFailure(s Snapshot) error {
	if s.Failure == nil {
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the snapshot failed"}
	}
	return &apitypes.Error{Code: apitypes.Conflict, Message: "the snapshot failed: " + *s.Failure}
}

// SnapshotCommand asks a host to snapshot a container.
type SnapshotCommand struct {
	Snapshot  uuid.UUID
	Workspace identity.WorkspaceID
	Container ContainerID
	Deadline  time.Time
	// Ready is the probe a pod's automatic snapshot waits for.
	Ready *apitypes.CheckpointSpec
	// Traceparent is the trace of the request that asked for it.
	Traceparent string
}

// PublishCommand asks a host to publish a container's filesystem as an
// image.
type PublishCommand struct {
	Request   uuid.UUID
	Workspace identity.WorkspaceID
	Container ContainerID
	Deadline  time.Time
}

// NetworkCommand gives a host a live container's outbound policy.
type NetworkCommand struct {
	Container ContainerID
	Policy    NetworkPolicy
	// Version orders policy changes; a host applies the newest.
	Version int
}

func (e *Execution) workloadCommands(ctx context.Context, host compute.HostID, out *HostCommands) error {
	snapshots, err := e.queries.PendingSnapshotsOnHost(ctx, host.Ref())
	if err != nil {
		return fmt.Errorf("list pending snapshots: %w", err)
	}
	for _, row := range snapshots {
		cmd := SnapshotCommand{
			Snapshot: row.ID, Workspace: identity.WorkspaceID(row.WorkspaceID), Container: ContainerID(row.ContainerID),
			Deadline: row.CreatedAt.Add(SnapshotDeadline), Traceparent: pick.Value(row.Traceparent),
		}
		if row.Automatic {
			if spec := row.Spec; spec.Checkpoint != nil && spec.Pod != nil && spec.Checkpoint.ReadinessPath != nil {
				cmd.Ready = spec.Checkpoint
			}
		}
		out.Snapshot = append(out.Snapshot, cmd)
	}
	publishes, err := e.queries.PendingFilesystemImagesOnHost(ctx, host.Ref())
	if err != nil {
		return fmt.Errorf("list pending filesystem images: %w", err)
	}
	for _, row := range publishes {
		out.Publish = append(out.Publish, PublishCommand{
			Request: row.ID, Workspace: identity.WorkspaceID(row.WorkspaceID), Container: ContainerID(row.ContainerID),
			Deadline: row.CreatedAt.Add(PublishDeadline),
		})
	}
	policies, err := e.queries.NetworkPoliciesOnHost(ctx, host.Ref())
	if err != nil {
		return fmt.Errorf("list network policies: %w", err)
	}
	for _, row := range policies {
		out.Network = append(out.Network, NetworkCommand{
			Container: ContainerID(row.ID), Policy: NetworkPolicy{Block: row.BlockNetwork, Allow: row.AllowList},
			Version: int(row.NetworkVersion),
		})
	}
	return nil
}

// Restore is the snapshot a starting container restores.
type Restore struct {
	Snapshot  uuid.UUID
	Workspace identity.WorkspaceID
	SHA256    string
	Automatic bool
}

// RestoreFor returns what a starting container restores, if anything.
func (e *Execution) RestoreFor(ctx context.Context, container ContainerID) (*Restore, error) {
	row, err := e.queries.RestoreSnapshot(ctx, uuid.UUID(container))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // No snapshot to restore is not an error.
	}
	if err != nil {
		return nil, fmt.Errorf("read restore snapshot: %w", err)
	}
	return &Restore{Snapshot: row.ID, Workspace: identity.WorkspaceID(row.WorkspaceID), SHA256: row.Sha256, Automatic: row.Automatic}, nil
}

// RestoreFailed stops offering an automatic snapshot a host could not
// restore; the container started cold.
func (e *Execution) RestoreFailed(ctx context.Context, snapshot uuid.UUID, reason string) error {
	if err := e.queries.RecordRestoreFailed(ctx, RecordRestoreFailedParams{ID: snapshot, Reason: reason}); err != nil {
		return fmt.Errorf("record restore failure: %w", err)
	}
	return nil
}

// RemoveArchive deletes a memory snapshot's stored archive.
type RemoveArchive func(ctx context.Context, workspace identity.WorkspaceID, snapshot uuid.UUID) error

// DeleteSnapshot deletes a workspace's memory snapshot once RemoveArchive
// has deleted its archive. It refuses one a host is still taking and one a
// pending or starting container restores.
func (e *Execution) DeleteSnapshot(ctx context.Context, workspace identity.WorkspaceID, id uuid.UUID) error {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		if err := q.LockSnapshot(ctx, LockSnapshotParams{ID: id, WorkspaceID: uuid.UUID(workspace)}); err != nil {
			return fmt.Errorf("lock snapshot: %w", err)
		}
		row, err := q.SnapshotForDelete(ctx, SnapshotForDeleteParams{ID: id, WorkspaceID: uuid.UUID(workspace)})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("read snapshot: %w", err)
		}
		switch {
		case apitypes.MemorySnapshotState(row.State) == apitypes.MemorySnapshotStatePending:
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the snapshot is still being taken"}
		case row.Restoring:
			return &apitypes.Error{Code: apitypes.Conflict, Message: "a container that has not started yet restores the snapshot"}
		}
		if err := q.DeleteSnapshot(ctx, id); err != nil {
			return fmt.Errorf("delete snapshot row: %w", err)
		}
		return e.RemoveArchive(ctx, workspace, id)
	})
	if err != nil {
		return fmt.Errorf("delete snapshot %s: %w", id, err)
	}
	return nil
}

const deletedWorkloadSnapshotBatch = 100

// DeleteSnapshotsOfDeletedWorkloads deletes, through DeleteSnapshot, the
// memory snapshots of deleted workloads and apps that no container still
// restores.
func (e *Execution) DeleteSnapshotsOfDeletedWorkloads(ctx context.Context) error {
	rows, err := e.queries.SnapshotsOfDeletedWorkloads(ctx, deletedWorkloadSnapshotBatch)
	if err != nil {
		return fmt.Errorf("read snapshots of deleted workloads: %w", err)
	}
	var errs []error
	for _, row := range rows {
		err := e.DeleteSnapshot(ctx, identity.WorkspaceID(row.WorkspaceID), row.ID)
		if err != nil && !errors.Is(err, ErrNotFound) && apitypes.CodeOf(err) != apitypes.Conflict {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// TakeAutomaticSnapshots requests a snapshot of the first ready container
// of every checkpoint-enabled release that has none, and fails snapshots and
// publishes whose container stopped or deadline passed. A release whose
// ready containers are all on hosts that said they cannot checkpoint gets a
// failed snapshot that says so, once for each such container.
func (e *Execution) TakeAutomaticSnapshots(ctx context.Context, log *slog.Logger) error {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		taken, err := e.queries.WithTx(tx).TakeAutomaticSnapshots(ctx, TakeAutomaticSnapshotsParams{
			Traceparent: telemetry.StoredTraceParent(ctx), HostCannot: hostCannotCheckpoint,
		})
		if err != nil {
			return fmt.Errorf("request automatic snapshots: %w", err)
		}
		wake := make([]string, 0, len(taken))
		for _, snapshot := range taken {
			if snapshot.State == string(apitypes.MemorySnapshotStatePending) {
				wake = append(wake, snapshot.HostID.String())
				continue
			}
			log.WarnContext(ctx, "automatic snapshot skipped",
				"container", snapshot.ContainerID, "host", snapshot.HostID, "reason", hostCannotCheckpoint)
		}
		return database.NotifyAll(ctx, tx, database.ChannelHost, wake)
	})
	if err != nil {
		return fmt.Errorf("automatic snapshots: %w", err)
	}
	stale, err := e.queries.FailStaleSnapshots(ctx, SnapshotDeadline.Seconds())
	if err != nil {
		return fmt.Errorf("fail stale snapshots: %w", err)
	}
	staleImages, err := e.queries.FailStaleFilesystemImages(ctx, PublishDeadline.Seconds())
	if err != nil {
		return fmt.Errorf("fail stale filesystem images: %w", err)
	}
	ids := make([]string, 0, len(stale)+len(staleImages))
	for _, id := range append(stale, staleImages...) {
		ids = append(ids, id.String())
	}
	if len(ids) == 0 {
		return nil
	}
	err = pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		return database.NotifyAll(ctx, tx, database.ChannelContainerOp, ids)
	})
	if err != nil {
		return fmt.Errorf("container operation: %w", err)
	}
	return nil
}

// FilesystemImage is a filesystem publish as its requester waits for it.
type FilesystemImage struct {
	State   string
	ImageID *string
	Failure *string
}

// CreateFilesystemImage records a publish of a ready container's
// filesystem and wakes its host.
func (e *Execution) CreateFilesystemImage(ctx context.Context, caller Caller, workspace identity.WorkspaceID, container ContainerID) (uuid.UUID, error) {
	var id uuid.UUID
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		if err := admitCaller(ctx, q, caller, workspace, container); err != nil {
			return err
		}
		row, err := q.LockSnapshotSource(ctx, LockSnapshotSourceParams{ID: uuid.UUID(container), WorkspaceID: uuid.UUID(workspace)})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock container: %w", err)
		}
		if ContainerState(row.State) != ContainerReady || row.HostID == nil {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "only a running container can be saved as an image"}
		}
		if id, err = q.InsertFilesystemImage(ctx, InsertFilesystemImageParams{WorkspaceID: uuid.UUID(workspace), ContainerID: row.ID}); err != nil {
			return fmt.Errorf("insert filesystem image: %w", err)
		}
		return database.Notify(ctx, tx, database.ChannelHost, row.HostID.String())
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("publish container %s: %w", container, err)
	}
	return id, nil
}

// WaitFilesystemImage waits until the publish is no longer in progress or
// ctx ends.
func (e *Execution) WaitFilesystemImage(ctx context.Context, listener *database.Listener, id uuid.UUID) (FilesystemImage, error) {
	return waitContainerOp(ctx, listener, id, "filesystem image", func() (FilesystemImage, bool, error) {
		row, err := e.queries.FilesystemImageView(ctx, id)
		if err != nil {
			return FilesystemImage{}, false, fmt.Errorf("read filesystem image: %w", err)
		}
		return FilesystemImage(row), row.State != "publishing", nil
	})
}

// FinishFilesystemImage records the host's outcome once. register makes
// the published reference an image of the workspace, outside this
// transaction, and returns its id.
func (e *Execution) FinishFilesystemImage(ctx context.Context, host compute.HostID, container ContainerID, request uuid.UUID, failure string, register func(identity.WorkspaceID) (string, error)) error {
	params := FinishFilesystemImageParams{ID: request, ContainerID: uuid.UUID(container), HostID: host.Ref(), State: "failed"}
	if failure == "" {
		view, err := e.queries.FilesystemImageView(ctx, request)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleSnapshot
		}
		if err != nil {
			return fmt.Errorf("read filesystem image: %w", err)
		}
		if view.State != "publishing" {
			return ErrStaleSnapshot
		}
		ws, err := e.workspaceOfContainer(ctx, e.queries, container)
		if err != nil {
			return err
		}
		if image, err := register(ws); err != nil {
			failure = "register image: " + err.Error()
		} else {
			params.State, params.ImageID = "published", &image
		}
	}
	if failure != "" {
		params.Failure = &failure
	}
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if _, err := e.queries.WithTx(tx).FinishFilesystemImage(ctx, params); errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleSnapshot
		} else if err != nil {
			return fmt.Errorf("finish filesystem image: %w", err)
		}
		return database.Notify(ctx, tx, database.ChannelContainerOp, request.String())
	})
	if err != nil {
		return fmt.Errorf("container operation: %w", err)
	}
	return nil
}

func (e *Execution) workspaceOfContainer(ctx context.Context, q *Queries, container ContainerID) (identity.WorkspaceID, error) {
	route, err := q.ContainerRoute(ctx, uuid.UUID(container))
	if err != nil {
		return identity.WorkspaceID{}, fmt.Errorf("read container: %w", err)
	}
	return identity.WorkspaceID(route.WorkspaceID), nil
}
