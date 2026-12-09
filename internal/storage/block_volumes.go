package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type BlockVolumeConfig struct {
	Fleet    string
	AWS      *aws.Config
	Endpoint string
	Regions  []string
	// ThrottlePause is the first pause of an account's EC2 calls after
	// EC2 throttles one; it doubles while the throttling lasts.
	ThrottlePause time.Duration
	// RetryBase and RetryCap bound the doubling delay before a volume
	// that waits on capacity or quota, or that failed, is tried again.
	RetryBase, RetryCap time.Duration
	// BlockedGrace is how long a volume may wait on something outside
	// storage, such as its host's instance ending, before the wait is
	// recorded as a failure. It must exceed the time compute takes to end a
	// lost host, or every lost host shows as a failure first.
	BlockedGrace time.Duration
	// DetachForceAfter is how long a detach may stay unfinished before it
	// is forced. A detach starts only once the holder released the volume
	// or EC2 reported the instance terminated, so forcing it never cuts off
	// a writer.
	DetachForceAfter time.Duration
	// LostAfter is how long EC2 must keep reporting no such volume before
	// the volume counts as gone. EC2 does not always show a volume it just
	// created.
	LostAfter time.Duration
}

func DefaultBlockVolumeConfig(fleet compute.Fleet) BlockVolumeConfig {
	return BlockVolumeConfig{
		Fleet: fleet.Name, AWS: &fleet.AWS, Endpoint: fleet.Endpoints.EC2, Regions: fleet.Regions,
		ThrottlePause: time.Second, RetryBase: 5 * time.Second, RetryCap: 5 * time.Minute,
		BlockedGrace: 10 * time.Minute, LostAfter: 10 * time.Minute, DetachForceAfter: time.Minute,
	}
}

func (c BlockVolumeConfig) supported() bool { return c.AWS != nil && c.AWS.Credentials != nil }

var ErrBlockVolumesUnsupported error = &apitypes.Error{Code: apitypes.Unsupported, Message: "this server has no cloud fleet to keep database volumes in"}

var ErrNoBlockVolume = errors.New("the container has no block volume on this host")

var ErrBlockVolumeLost = errors.New("the block volume no longer exists in EC2")

var ErrStaleBlockVolumeLease = errors.New("the container does not hold the block volume")

var ErrHostBootUnknown = errors.New("the host has reported no boot id, so a mount on it cannot be told from an earlier boot's")

var ErrBlockVolumeInUse error = &apitypes.Error{Code: apitypes.Conflict, Message: "the block volume's database is not deleted"}

type BlockVolumeState string

const (
	BlockVolumePending   BlockVolumeState = "pending"
	BlockVolumeCreating  BlockVolumeState = "creating"
	BlockVolumeAvailable BlockVolumeState = "available"
	BlockVolumeAttaching BlockVolumeState = "attaching"
	BlockVolumeAttached  BlockVolumeState = "attached"
	BlockVolumeReleased  BlockVolumeState = "released"
	BlockVolumeDetaching BlockVolumeState = "detaching"
	BlockVolumeDeleting  BlockVolumeState = "deleting"
	BlockVolumeLost      BlockVolumeState = "lost"
)

type BlockVolumeWait string

const (
	BlockVolumeThrottled BlockVolumeWait = "throttled"
	BlockVolumeCapacity  BlockVolumeWait = "capacity"
	BlockVolumeQuota     BlockVolumeWait = "quota"
)

type BlockVolumeBusy string

const (
	BlockVolumeHeld   BlockVolumeBusy = "held"
	BlockVolumeMoving BlockVolumeBusy = "moving"
)

type BlockVolumeBusyError struct {
	Volume uuid.UUID
	Reason BlockVolumeBusy
}

func (e *BlockVolumeBusyError) Error() string {
	if e.Reason == BlockVolumeHeld {
		return fmt.Sprintf("block volume %s is held by another container", e.Volume)
	}
	return fmt.Sprintf("block volume %s is not attached to this host yet", e.Volume)
}

type BlockVolumeSpec struct {
	SizeGiB    int32
	IOPS       int32
	Throughput int32
	// RestoreFrom is the ready backup of this workspace the volume is
	// made from; nil makes an empty volume.
	RestoreFrom *uuid.UUID
}

type BlockVolumeGrant struct {
	Volume        uuid.UUID
	EC2VolumeID   string
	Epoch         int64
	FormatAllowed bool
}

type HostBlockVolume struct {
	Volume      uuid.UUID
	Container   uuid.UUID
	EC2VolumeID string
	SizeGiB     int32
	Epoch       int64
}

func (s *Storage) BlockVolumesSupported() bool { return s.config.BlockVolumes.supported() }

func (s *Storage) CreateBlockVolume(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, spec BlockVolumeSpec) (uuid.UUID, error) {
	if !s.config.BlockVolumes.supported() {
		return uuid.Nil, ErrBlockVolumesUnsupported
	}
	if spec.SizeGiB <= 0 || spec.IOPS <= 0 || spec.Throughput <= 0 {
		return uuid.Nil, apitypes.Invalid("a block volume needs a positive size, IOPS and throughput")
	}
	id, err := s.queries.WithTx(tx).InsertBlockVolume(ctx, InsertBlockVolumeParams{
		WorkspaceID: uuid.UUID(workspace), SizeGib: spec.SizeGiB, Iops: spec.IOPS, Throughput: spec.Throughput,
		SourceSnapshotID: spec.RestoreFrom,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrNotFound
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("create block volume: %w", err)
	}
	return id, nil
}

func (s *Storage) GrowBlockVolume(ctx context.Context, tx pgx.Tx, id uuid.UUID, targetGiB int32) error {
	n, err := s.queries.WithTx(tx).SetBlockVolumeTarget(ctx, SetBlockVolumeTargetParams{ID: id, TargetGib: targetGiB})
	if err != nil {
		return fmt.Errorf("grow block volume: %w", err)
	}
	if n == 0 {
		return nil
	}
	return database.Notify(ctx, tx, database.ChannelBlockVolume, id.String())
}

func (s *Storage) DeleteBlockVolume(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	n, err := s.queries.WithTx(tx).RequestBlockVolumeDelete(ctx, id)
	if err != nil {
		return fmt.Errorf("delete block volume: %w", err)
	}
	if n == 0 {
		exists, err := s.queries.WithTx(tx).BlockVolumeExists(ctx, id)
		if err != nil {
			return fmt.Errorf("read block volume: %w", err)
		}
		if !exists {
			return ErrNotFound
		}
		return ErrBlockVolumeInUse
	}
	return database.Notify(ctx, tx, database.ChannelBlockVolume, id.String())
}

func (s *Storage) AcquireBlockVolume(ctx context.Context, host compute.HostID, container uuid.UUID) (BlockVolumeGrant, error) {
	var grant BlockVolumeGrant
	var moving *BlockVolumeBusyError
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		v, err := q.LockContainerBlockVolume(ctx, LockContainerBlockVolumeParams{ContainerID: container, HostID: host.Ref()})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoBlockVolume
		}
		if err != nil {
			return fmt.Errorf("lock block volume: %w", err)
		}
		state := BlockVolumeState(v.State)
		switch {
		case state == BlockVolumeLost:
			return ErrBlockVolumeLost
		case v.DeleteRequestedAt != nil:
			return ErrNoBlockVolume
		case v.BootID == "":
			return ErrHostBootUnknown
		}
		grant = BlockVolumeGrant{Volume: v.ID, Epoch: v.Epoch, FormatAllowed: v.FormattedAt == nil && v.SourceSnapshotID == nil}
		if v.Ec2VolumeID != nil {
			grant.EC2VolumeID = *v.Ec2VolumeID
		}
		here := v.AttachHostID != nil && *v.AttachHostID == uuid.UUID(host)
		attached := here && (state == BlockVolumeAttached || state == BlockVolumeReleased)
		stopped := v.HolderState != nil && *v.HolderState == "stopped"
		unmounted := v.MountedAt == nil || v.HolderBootID == nil || *v.HolderBootID != v.BootID
		switch {
		case v.HolderContainerID != nil && *v.HolderContainerID == container && v.ReleasedAt == nil && attached:
			if v.MountedAt != nil && unmounted {
				if err := q.ForgetBlockVolumeMount(ctx, v.ID); err != nil {
					return fmt.Errorf("forget block volume mount: %w", err)
				}
			}
			return nil
		case attached && (v.HolderContainerID == nil || (stopped && (v.ReleasedAt != nil || unmounted))):
			if grant.Epoch, err = q.GrantBlockVolume(ctx, GrantBlockVolumeParams{ID: v.ID, ContainerID: &container}); err != nil {
				return fmt.Errorf("grant block volume: %w", err)
			}
			return nil
		case v.HolderContainerID != nil && (!stopped || v.ReleasedAt == nil):
			return &BlockVolumeBusyError{Volume: v.ID, Reason: BlockVolumeHeld}
		}
		moving = &BlockVolumeBusyError{Volume: v.ID, Reason: BlockVolumeMoving}
		return database.Notify(ctx, tx, database.ChannelBlockVolume, v.ID.String())
	})
	if err == nil && moving != nil {
		err = moving
	}
	if err != nil {
		return BlockVolumeGrant{}, fmt.Errorf("acquire block volume: %w", err)
	}
	return grant, nil
}

func (s *Storage) ReportBlockVolumeMounted(ctx context.Context, host compute.HostID, container uuid.UUID, epoch int64) error {
	n, err := s.queries.MarkBlockVolumeMounted(ctx, MarkBlockVolumeMountedParams{ContainerID: &container, Epoch: epoch, HostID: host.Ref()})
	if err != nil {
		return fmt.Errorf("record block volume mount: %w", err)
	}
	if n == 0 {
		return ErrStaleBlockVolumeLease
	}
	return nil
}

func (s *Storage) ReleaseBlockVolume(ctx context.Context, host compute.HostID, container uuid.UUID, epoch int64) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		id, err := s.queries.WithTx(tx).ReleaseBlockVolume(ctx, ReleaseBlockVolumeParams{ContainerID: &container, Epoch: epoch, HostID: host.Ref()})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleBlockVolumeLease
		}
		if err != nil {
			return err
		}
		return database.Notify(ctx, tx, database.ChannelBlockVolume, id.String())
	})
	if err != nil {
		return fmt.Errorf("release block volume: %w", err)
	}
	return nil
}

// RecordBlockVolumeGrowFailure records why the volume's holder could not
// grow its filesystem to the volume's size, or with no failure that it did.
func (s *Storage) RecordBlockVolumeGrowFailure(ctx context.Context, host compute.HostID, container uuid.UUID, epoch int64, failure *string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		var id uuid.UUID
		var err error
		if failure == nil {
			id, err = q.ClearBlockVolumeGrowFailure(ctx, ClearBlockVolumeGrowFailureParams{ContainerID: &container, Epoch: epoch, HostID: host.Ref()})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
		} else {
			id, err = q.SetBlockVolumeGrowFailure(ctx, SetBlockVolumeGrowFailureParams{
				ContainerID: &container, Epoch: epoch, HostID: host.Ref(), Message: new(database.Truncate(*failure, maxFailureMessage)),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrStaleBlockVolumeLease
			}
		}
		if err != nil {
			return err
		}
		return database.Notify(ctx, tx, database.ChannelBlockVolume, id.String())
	})
	if err != nil {
		return fmt.Errorf("record block volume grow failure: %w", err)
	}
	return nil
}

func (s *Storage) HostBlockVolumes(ctx context.Context, host compute.HostID) ([]HostBlockVolume, error) {
	rows, err := s.queries.HostBlockVolumes(ctx, host.Ref())
	if err != nil {
		return nil, fmt.Errorf("list host block volumes: %w", err)
	}
	out := make([]HostBlockVolume, len(rows))
	for n, row := range rows {
		out[n] = HostBlockVolume{Volume: row.ID, Container: *row.ContainerID, EC2VolumeID: *row.Ec2VolumeID, SizeGiB: row.SizeGib, Epoch: row.Epoch}
	}
	return out, nil
}
