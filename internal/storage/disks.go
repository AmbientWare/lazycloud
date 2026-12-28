package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// MinDiskBytes is the smallest disk; hostproto bounds the rest.
const MinDiskBytes = 1 << 30

// ErrStaleLease means a disk call came from a container that no longer
// holds the disk, or whose container has stopped.
var ErrStaleLease = errors.New("the container does not hold the disk")

type holder struct {
	container                    *uuid.UUID
	state, stopReason, hostState *string
	released                     bool
}

func (h holder) held() bool {
	if h.container == nil || h.state == nil {
		return false
	}
	if *h.state != "stopped" {
		return true
	}
	if h.released || (h.stopReason != nil && *h.stopReason == "host_lost") {
		return false
	}
	return h.hostState == nil || (*h.hostState != "lost" && *h.hostState != "retired")
}

func (h holder) status() apitypes.DiskStatus {
	switch {
	case !h.held():
		return apitypes.Detached
	case *h.state == "stopped":
		return apitypes.Saving
	}
	return apitypes.Attached
}

func holdDisk(ctx context.Context, q *Queries, workspace uuid.UUID, name string) (ActiveDiskRow, error) {
	if err := q.LockDisk(ctx, LockDiskParams{WorkspaceID: workspace, Name: name}); err != nil {
		return ActiveDiskRow{}, fmt.Errorf("lock disk: %w", err)
	}
	disk, err := q.ActiveDisk(ctx, ActiveDiskParams{WorkspaceID: workspace, Name: name})
	if err != nil {
		return ActiveDiskRow{}, fmt.Errorf("read disk: %w", err)
	}
	return disk, nil
}

func lockedHolder(d ActiveDiskRow) holder {
	return holder{d.HolderContainerID, d.HolderState, d.HolderStopReason, d.HolderHostState, d.ReleasedAt != nil}
}

// DiskGeneration is one published generation of a disk: its number and
// the sha256 of its stored index, which the disk engine keeps at
// manifests/<generation as 12 digits>-<sha256> under the disk's prefix.
type DiskGeneration struct {
	Generation  int64
	IndexSHA256 string
}

// DiskLease is a container's hold on a disk. Token fences every publish,
// and Read reads the disk's objects.
type DiskLease struct {
	Disk      uuid.UUID
	Workspace identity.WorkspaceID
	SizeBytes int64
	Token     []byte
	// Newest is the newest published generation; nil for a disk never
	// published.
	Newest *DiskGeneration
	Read   Grant
}

type DiskGrowth struct {
	// TotalBytes is what the workspace's live disks would declare, counted
	// as AcquireDisk counts them against the plan.
	TotalBytes int64
	// Growing are the declared disks that would be created or grown.
	Growing []string
}

// DeclaredDiskGrowth is what declared, sizes by disk name, would do to the
// workspace's live disks. Disks grow and never shrink, so a declaration at
// or below a disk's size changes nothing.
func DeclaredDiskGrowth(ctx context.Context, db DBTX, workspace uuid.UUID, declared map[string]int64) (DiskGrowth, error) {
	params := DeclaredDiskGrowthParams{WorkspaceID: workspace}
	for name, size := range declared {
		params.Names = append(params.Names, name)
		params.Sizes = append(params.Sizes, size)
	}
	row, err := New(db).DeclaredDiskGrowth(ctx, params)
	if err != nil {
		return DiskGrowth{}, fmt.Errorf("read declared disk growth: %w", err)
	}
	return DiskGrowth(row), nil
}

// AcquireDisk gives container the disk its release declares by name, with
// a read grant of its objects as GrantDiskRead issues, creating the disk on
// first use and growing it to the declared size. The same container
// acquiring again gets its lease back. Another holder that still keeps the
// disk is a conflict; the host retries.
func (s *Storage) AcquireDisk(ctx context.Context, host compute.HostID, container uuid.UUID, name string) (DiskLease, error) {
	declared, err := s.queries.DeclaredDisk(ctx, DeclaredDiskParams{ContainerID: container, HostID: host.Ref(), Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return DiskLease{}, ErrStaleLease
	}
	if err != nil {
		return DiskLease{}, fmt.Errorf("read declared disk: %w", err)
	}
	if declared.SizeBytes < MinDiskBytes || declared.SizeBytes > hostproto.MaxDiskBytes || declared.SizeBytes%hostproto.DiskBlockBytes != 0 {
		return DiskLease{}, apitypes.Invalid("disk %s size %d is not a multiple of 4096 between 1Gi and 1Ti", name, declared.SizeBytes)
	}
	workspace := identity.WorkspaceID(declared.WorkspaceID)
	store, err := s.workspaceStore(ctx, workspace)
	if err != nil {
		return DiskLease{}, err
	}
	lease := DiskLease{Workspace: workspace}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		sizes, err := q.WorkspaceDiskBytes(ctx, WorkspaceDiskBytesParams{WorkspaceID: declared.WorkspaceID, Name: name})
		if err != nil {
			return fmt.Errorf("read declared disk sizes: %w", err)
		}
		if declared.SizeBytes > sizes.Own {
			if err := billing.AdmitDisk(ctx, tx, declared.WorkspaceID, sizes.Others+declared.SizeBytes); err != nil {
				return err
			}
		}
		if err := q.InsertDisk(ctx, InsertDiskParams{WorkspaceID: declared.WorkspaceID, Name: name, SizeBytes: declared.SizeBytes}); err != nil {
			return fmt.Errorf("create disk: %w", err)
		}
		disk, err := holdDisk(ctx, q, declared.WorkspaceID, name)
		if err != nil {
			return err
		}
		token := disk.LeaseToken
		mine := disk.HolderContainerID != nil && *disk.HolderContainerID == container
		if !mine {
			if lockedHolder(disk).held() {
				return conflict("disk %s is held by container %s", name, *disk.HolderContainerID)
			}
			token = make([]byte, 32)
			_, _ = rand.Read(token)
			if err := q.TakeDiskLease(ctx, TakeDiskLeaseParams{ID: disk.ID, ContainerID: &container, LeaseToken: token}); err != nil {
				return fmt.Errorf("take disk lease: %w", err)
			}
		}
		size := max(disk.SizeBytes, declared.SizeBytes)
		if size > disk.SizeBytes {
			if err := q.GrowDisk(ctx, GrowDiskParams{ID: disk.ID, SizeBytes: size}); err != nil {
				return fmt.Errorf("grow disk: %w", err)
			}
		}
		lease.Disk, lease.SizeBytes, lease.Token = disk.ID, size, token
		if disk.IndexSha256 != nil {
			lease.Newest = &DiskGeneration{Generation: disk.Generation, IndexSHA256: *disk.IndexSha256}
		}
		return nil
	})
	if err != nil {
		return DiskLease{}, fmt.Errorf("acquire disk %s: %w", name, err)
	}
	if lease.Read, err = s.grant(ctx, host, store, declared.WorkspaceID, diskPrefix(lease.Disk)); err != nil {
		return DiskLease{}, fmt.Errorf("acquire disk %s: %w", name, err)
	}
	return lease, nil
}

// GrantDiskRead issues the host holding disk under the lease a credential
// that reads the disk's objects, its generations' indexes and frames, and
// nothing else. Garage keys cannot be scoped to a prefix, so there it reads the
// workspace bucket. The object store's refusal is a *StoreRefusedError.
func (s *Storage) GrantDiskRead(ctx context.Context, host compute.HostID, container, disk uuid.UUID, token []byte) (Grant, error) {
	var row LockLeasedDiskRow
	err := s.withDiskLease(ctx, host, container, disk, token, func(_ *Queries, locked LockLeasedDiskRow) error {
		row = locked
		return nil
	})
	if err != nil {
		return Grant{}, fmt.Errorf("grant disk reads: %w", err)
	}
	if row.Bucket == nil || row.Region == nil {
		return Grant{}, apitypes.Invalid("disk %s has no workspace bucket", disk)
	}
	store, err := s.storeOf(ctx, *row.Bucket, *row.Region, row.ConnectionID)
	if err != nil {
		return Grant{}, err
	}
	return s.grant(ctx, host, store, row.WorkspaceID, diskPrefix(disk))
}

func (s *Storage) withDiskLease(ctx context.Context, host compute.HostID, container, disk uuid.UUID, token []byte, fn func(*Queries, LockLeasedDiskRow) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := q.LockLeasedDisk(ctx, LockLeasedDiskParams{ID: disk, ContainerID: &container, LeaseToken: token, HostID: host.Ref()})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleLease
		}
		if err != nil {
			return fmt.Errorf("lock disk lease: %w", err)
		}
		return fn(q, row)
	})
}

// RecordDiskGeneration accepts the next generation from the lease holder,
// whose new frames hold addedBytes, and returns the generations former
// holders uploaded after losing the disk, which the holder collects. A
// replay of the recorded generation with the same index succeeds, so the
// host can retry after a lost reply. A container that lost the disk has its
// upload recorded for the holder to collect, and returned until its index
// is collected.
func (s *Storage) RecordDiskGeneration(ctx context.Context, host compute.HostID, container, disk uuid.UUID, token []byte, g DiskGeneration, addedBytes int64) ([]DiskGeneration, error) {
	if !hostproto.IsSHA256(g.IndexSHA256) {
		return nil, apitypes.Invalid("index sha256 %q is not 64 lowercase hex digits", g.IndexSHA256)
	}
	var orphans []DiskGeneration
	err := s.withDiskLease(ctx, host, container, disk, token, func(q *Queries, row LockLeasedDiskRow) error {
		for _, name := range row.OrphanedIndexes {
			number, sha, _ := strings.Cut(name, "-")
			if n, err := strconv.ParseInt(number, 10, 64); err == nil {
				orphans = append(orphans, DiskGeneration{Generation: n, IndexSHA256: sha})
			}
		}
		if g.Generation == row.Generation && row.IndexSha256 != nil && *row.IndexSha256 == g.IndexSHA256 {
			return nil
		}
		if g.Generation != row.Generation+1 {
			return conflict("generation %d does not follow the recorded %d", g.Generation, row.Generation)
		}
		return q.AdvanceDisk(ctx, AdvanceDiskParams{ID: disk, Generation: g.Generation, IndexSha256: &g.IndexSHA256, AddedBytes: max(addedBytes, 0)})
	})
	if errors.Is(err, ErrStaleLease) {
		if recordErr := s.queries.RecordOrphanedIndex(ctx, RecordOrphanedIndexParams{
			ID: disk, ContainerID: container, HostID: host.Ref(), Name: hostproto.DiskIndexName(g.Generation, g.IndexSHA256),
		}); recordErr != nil {
			err = errors.Join(err, fmt.Errorf("record the orphaned index: %w", recordErr))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("record disk generation: %w", err)
	}
	return orphans, nil
}

const maxCollectKeys = 1000

// CollectDisk deletes keys, objects of the disk that generation, a recorded
// one, no longer reads. The keys are deleted while the lease's row lock is
// held: no other container can take the disk or record a generation until
// they are gone, and a holder that lost the lease deletes nothing. Keys
// other than the disk's frames and its indexes but the recorded one are
// refused. An orphaned index is collected once its key is deleted.
func (s *Storage) CollectDisk(ctx context.Context, host compute.HostID, container, disk uuid.UUID, token []byte, base int64, keys []string, removedBytes int64) error {
	if len(keys) > maxCollectKeys {
		return apitypes.Invalid("collect at most %d keys at once, got %d", maxCollectKeys, len(keys))
	}
	err := s.withDiskLease(ctx, host, container, disk, token, func(q *Queries, row LockLeasedDiskRow) error {
		if base > row.Generation {
			return apitypes.Invalid("generation %d is past the recorded generation %d", base, row.Generation)
		}
		for _, key := range keys {
			if !collectable(disk, row, key) {
				return apitypes.Invalid("key %q is not a frame or a former index of disk %s", key, disk)
			}
		}
		if len(keys) > 0 {
			if row.Bucket == nil || row.Region == nil {
				return apitypes.Invalid("disk %s has no workspace bucket", disk)
			}
			store, err := s.storeOf(ctx, *row.Bucket, *row.Region, row.ConnectionID)
			if err != nil {
				return err
			}
			if err := s.deleteKeys(ctx, store, keys); err != nil {
				return fmt.Errorf("delete collected objects: %w", err)
			}
		}
		return q.RecordDiskCollected(ctx, RecordDiskCollectedParams{ID: disk, ContainerID: &container, LeaseToken: token, RemovedBytes: max(removedBytes, 0), Keys: keys})
	})
	if err != nil {
		return fmt.Errorf("collect disk: %w", err)
	}
	return nil
}

func collectable(disk uuid.UUID, row LockLeasedDiskRow, key string) bool {
	if name, ok := hostproto.StoredDiskIndex(disk.String(), key); ok {
		return row.IndexSha256 == nil || name != hostproto.DiskIndexName(row.Generation, *row.IndexSha256)
	}
	_, frame := hostproto.StoredDiskFrame(disk.String(), key)
	return frame
}

// ReleaseDisk ends a lease after the holder's final publish, clearing any
// failure it recorded. With lost, why the host stopped serving the disk
// before it released it, the release is recorded as failed for that reason
// until the next lease. It may follow the container's stop, so it checks
// only the token.
func (s *Storage) ReleaseDisk(ctx context.Context, container, disk uuid.UUID, token []byte, lost string) error {
	params := ReleaseDiskParams{ID: disk, ContainerID: &container, LeaseToken: token}
	if lost != "" {
		params.Operation, params.Message = failureColumns(DiskFailure{Operation: apitypes.DiskOperationRelease, Message: lost})
	}
	n, err := s.queries.ReleaseDisk(ctx, params)
	if err != nil {
		return fmt.Errorf("release disk: %w", err)
	}
	if n == 0 {
		return ErrStaleLease
	}
	return nil
}

const maxFailureMessage = 4096

// DiskFailure is why a holder's publish or release failed.
type DiskFailure struct {
	Operation apitypes.DiskOperation
	Message   string
}

// RecordDiskFailure records the holder's latest failure, or clears it when
// failure is nil, until the lease is released. A longer message keeps its
// first maxFailureMessage bytes.
func (s *Storage) RecordDiskFailure(ctx context.Context, container, disk uuid.UUID, token []byte, failure *DiskFailure) error {
	params := SetDiskFailureParams{ID: disk, ContainerID: &container, LeaseToken: token}
	if failure != nil {
		params.Operation, params.Message = failureColumns(*failure)
	}
	n, err := s.queries.SetDiskFailure(ctx, params)
	if err != nil {
		return fmt.Errorf("record disk failure: %w", err)
	}
	if n == 0 {
		return ErrStaleLease
	}
	return nil
}

func failureColumns(failure DiskFailure) (operation, message *string) {
	kept := strings.ToValidUTF8(failure.Message[:min(len(failure.Message), maxFailureMessage)], "")
	return (*string)(&failure.Operation), &kept
}

func diskOut(row ListDisksRow) apitypes.Disk {
	status := holder{row.HolderContainerID, row.HolderState, row.HolderStopReason, row.HolderHostState, row.ReleasedAt != nil}.status()
	out := apitypes.Disk{
		Id: row.ID, Name: row.Name, SizeBytes: row.SizeBytes, StoredBytes: row.StoredBytes, Generation: row.Generation,
		Status: status, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if row.FailedOperation != nil && row.FailureMessage != nil && row.FailedAt != nil {
		out.Failure = &apitypes.DiskFailure{Operation: apitypes.DiskOperation(*row.FailedOperation), Message: *row.FailureMessage, FailedAt: *row.FailedAt}
	}
	if status != apitypes.Detached {
		out.HolderContainerId = row.HolderContainerID
		if row.HolderApp != nil && row.HolderKind != nil && row.HolderWorkload != nil {
			out.Holder = &apitypes.WorkloadRef{App: *row.HolderApp, Kind: apitypes.WorkloadKind(*row.HolderKind), Name: *row.HolderWorkload}
		}
	}
	return out
}

// ListDisks returns a page of active disks by name.
func (s *Storage) ListDisks(ctx context.Context, workspace identity.WorkspaceID, cursor string, limit int) (apitypes.DiskPage, error) {
	after := ""
	if err := apitypes.DecodeCursor(cursor, &after); err != nil {
		return apitypes.DiskPage{}, err
	}
	size := database.PageSize[int32](limit)
	rows, err := s.queries.ListDisks(ctx, ListDisksParams{WorkspaceID: uuid.UUID(workspace), After: after, MaxRows: size + 1})
	if err != nil {
		return apitypes.DiskPage{}, fmt.Errorf("list disks: %w", err)
	}
	rows, more := database.Page(rows, size)
	page := apitypes.DiskPage{Disks: make([]apitypes.Disk, len(rows))}
	for n, row := range rows {
		page.Disks[n] = diskOut(row)
	}
	if more {
		page.NextCursor = new(apitypes.EncodeCursor(rows[len(rows)-1].Name))
	}
	return page, nil
}

// GetDisk returns the active disk with name.
func (s *Storage) GetDisk(ctx context.Context, workspace identity.WorkspaceID, name string) (apitypes.Disk, error) {
	rows, err := s.queries.ListDisks(ctx, ListDisksParams{WorkspaceID: uuid.UUID(workspace), Name: &name, MaxRows: 1})
	if err != nil {
		return apitypes.Disk{}, fmt.Errorf("read disk: %w", err)
	}
	if len(rows) == 0 {
		return apitypes.Disk{}, apitypes.Missing(ErrNotFound, "disk %s", name)
	}
	return diskOut(rows[0]), nil
}

// DeleteDisk marks the disk deleting, which frees its name; the sweep
// removes its bytes. It is refused while a holder keeps the disk.
func (s *Storage) DeleteDisk(ctx context.Context, workspace identity.WorkspaceID, name string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		disk, err := holdDisk(ctx, q, uuid.UUID(workspace), name)
		if errors.Is(err, pgx.ErrNoRows) {
			return apitypes.Missing(ErrNotFound, "disk %s", name)
		}
		if err != nil {
			return err
		}
		if lockedHolder(disk).held() {
			return conflict("stop container %s before deleting disk %s", *disk.HolderContainerID, name)
		}
		return q.MarkDiskDeleting(ctx, disk.ID)
	})
	if err != nil {
		return fmt.Errorf("delete disk %s: %w", name, err)
	}
	return nil
}
