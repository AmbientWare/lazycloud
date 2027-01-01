package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type BlockVolumeSnapshotKind string

const (
	BlockVolumeSnapshotScheduled BlockVolumeSnapshotKind = "scheduled"
	BlockVolumeSnapshotManual    BlockVolumeSnapshotKind = "manual"
	BlockVolumeSnapshotUpgrade   BlockVolumeSnapshotKind = "upgrade"
	BlockVolumeSnapshotFinal     BlockVolumeSnapshotKind = "final"
)

func (k BlockVolumeSnapshotKind) needsFreeVolume() bool {
	return k == BlockVolumeSnapshotUpgrade || k == BlockVolumeSnapshotFinal
}

type BlockVolumeSnapshotState string

const (
	BlockVolumeSnapshotCreating BlockVolumeSnapshotState = "creating"
	BlockVolumeSnapshotReady    BlockVolumeSnapshotState = "ready"
	BlockVolumeSnapshotFailed   BlockVolumeSnapshotState = "failed"
	BlockVolumeSnapshotDeleting BlockVolumeSnapshotState = "deleting"
)

var ErrBlockVolumeNotSnapshottable error = &apitypes.Error{
	Code: apitypes.Conflict, Message: "the block volume has never been mounted, is lost or is being deleted, so there is nothing to snapshot",
}

type BlockVolumeSnapshotRequest struct {
	Volume    uuid.UUID
	Kind      BlockVolumeSnapshotKind
	ExpiresAt *time.Time
}

type BlockVolumeSnapshot struct {
	ID           uuid.UUID
	Volume       *uuid.UUID
	Database     uuid.UUID
	DatabaseName string
	Engine       string
	MajorVersion int32
	Kind         BlockVolumeSnapshotKind
	State        BlockVolumeSnapshotState
	TakenAt      time.Time
	ExpiresAt    *time.Time
	// Bytes is the size of the volume the snapshot restores to, and
	// DataBytes what the snapshot holds, which counts toward the backup
	// storage billing charges for.
	Bytes     *int64
	DataBytes *int64
}

type BlockVolumeSnapshotPage struct {
	Snapshots  []BlockVolumeSnapshot
	NextCursor *string
}

// RequestBlockVolumeSnapshot returns ErrBlockVolumeNotSnapshottable for a
// volume no host has mounted: EC2 would snapshot blocks that hold no
// filesystem and report the snapshot complete.
func (s *Storage) RequestBlockVolumeSnapshot(ctx context.Context, tx pgx.Tx, req BlockVolumeSnapshotRequest) (uuid.UUID, error) {
	q := s.queries.WithTx(tx)
	id, err := q.InsertBlockVolumeSnapshot(ctx, InsertBlockVolumeSnapshotParams{BlockVolumeID: req.Volume, Kind: string(req.Kind), ExpiresAt: req.ExpiresAt})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrBlockVolumeNotSnapshottable
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("request block volume snapshot: %w", err)
	}
	if req.Kind != BlockVolumeSnapshotFinal {
		if err := q.ExpireFailedVolumeBackups(ctx, &req.Volume); err != nil {
			return uuid.Nil, fmt.Errorf("expire failed block volume backups: %w", err)
		}
	}
	if err := database.Notify(ctx, tx, database.ChannelBlockVolume, id.String()); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// BlockVolumeSnapshotTaken reports whether the snapshot holds the volume as
// it was: EC2 fixes what a snapshot holds when it starts it, so the volume
// may change before the snapshot is ready. ok is false for one that failed
// or is gone, and for one EC2 did not start within limit.
func (s *Storage) BlockVolumeSnapshotTaken(ctx context.Context, tx pgx.Tx, id uuid.UUID, limit time.Duration) (taken, ok bool, err error) {
	row, err := s.queries.WithTx(tx).BlockVolumeSnapshotProgress(ctx, BlockVolumeSnapshotProgressParams{ID: id, LimitSeconds: limit.Seconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read block volume snapshot %s: %w", id, err)
	}
	state := BlockVolumeSnapshotState(row.State)
	return row.Taken, state != BlockVolumeSnapshotFailed && state != BlockVolumeSnapshotDeleting && (row.Taken || !row.Overdue), nil
}

// DropUntakenBlockVolumeSnapshot withdraws a request EC2 has not started.
func (s *Storage) DropUntakenBlockVolumeSnapshot(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	dropped, err := s.queries.WithTx(tx).DropUntakenBlockVolumeSnapshot(ctx, id)
	if err != nil {
		return fmt.Errorf("drop block volume snapshot %s: %w", id, err)
	}
	if dropped == 0 {
		return nil
	}
	return wakeBlockVolumes(ctx, tx, id)
}

// DropUntakenBlockVolumeSnapshots withdraws every request for the volume EC2
// has not started, for a volume that is about to hold something else.
func (s *Storage) DropUntakenBlockVolumeSnapshots(ctx context.Context, tx pgx.Tx, volume uuid.UUID) error {
	dropped, err := s.queries.WithTx(tx).DropUntakenBlockVolumeSnapshotsOf(ctx, &volume)
	if err != nil {
		return fmt.Errorf("drop snapshots of block volume %s: %w", volume, err)
	}
	for _, id := range dropped {
		if err := wakeBlockVolumes(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// MakeDatabaseBackupFinal makes an earlier backup one a deleted database
// leaves behind. ok is false for one that failed or is gone.
func (s *Storage) MakeDatabaseBackupFinal(ctx context.Context, tx pgx.Tx, id uuid.UUID) (ok bool, err error) {
	row, err := s.queries.WithTx(tx).MakeBlockVolumeSnapshotFinal(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("make backup %s final: %w", id, err)
	}
	if BlockVolumeSnapshotState(row.State) != BlockVolumeSnapshotReady {
		return true, nil
	}
	return true, s.ExpireDatabaseBackups(ctx, tx, row.DatabaseID)
}

func snapshotOut(row ListBlockVolumeSnapshotsRow) BlockVolumeSnapshot {
	return BlockVolumeSnapshot{
		ID: row.ID, Volume: row.BlockVolumeID, Database: row.DatabaseID, DatabaseName: row.DatabaseName, Engine: row.Engine,
		MajorVersion: row.MajorVersion, Kind: BlockVolumeSnapshotKind(row.Kind), State: BlockVolumeSnapshotState(row.State),
		TakenAt: row.TakenAt, ExpiresAt: row.ExpiresAt, Bytes: row.Bytes, DataBytes: row.DataBytes,
	}
}

func (s *Storage) ListBlockVolumeSnapshots(ctx context.Context, workspace identity.WorkspaceID, of *uuid.UUID, cursor string, limit int) (BlockVolumeSnapshotPage, error) {
	var before *uuid.UUID
	if err := apitypes.DecodeCursor(cursor, &before); err != nil {
		return BlockVolumeSnapshotPage{}, err
	}
	size := database.PageSize[int32](limit)
	rows, err := s.queries.ListBlockVolumeSnapshots(ctx, ListBlockVolumeSnapshotsParams{
		WorkspaceID: uuid.UUID(workspace), DatabaseID: of, Before: before, MaxRows: size + 1,
	})
	if err != nil {
		return BlockVolumeSnapshotPage{}, fmt.Errorf("list block volume snapshots: %w", err)
	}
	rows, more := database.Page(rows, size)
	page := BlockVolumeSnapshotPage{Snapshots: make([]BlockVolumeSnapshot, len(rows))}
	for n, row := range rows {
		page.Snapshots[n] = snapshotOut(row)
	}
	if more {
		page.NextCursor = new(apitypes.EncodeCursor(rows[len(rows)-1].ID))
	}
	return page, nil
}

func (s *Storage) GetBlockVolumeSnapshot(ctx context.Context, workspace identity.WorkspaceID, id uuid.UUID) (BlockVolumeSnapshot, error) {
	rows, err := s.queries.ListBlockVolumeSnapshots(ctx, ListBlockVolumeSnapshotsParams{WorkspaceID: uuid.UUID(workspace), ID: &id, MaxRows: 1})
	if err != nil {
		return BlockVolumeSnapshot{}, fmt.Errorf("read block volume snapshot: %w", err)
	}
	if len(rows) == 0 {
		return BlockVolumeSnapshot{}, apitypes.Missing(ErrNotFound, "backup %s", id)
	}
	return snapshotOut(rows[0]), nil
}

func (s *Storage) DeleteBlockVolumeSnapshot(ctx context.Context, workspace identity.WorkspaceID, id uuid.UUID) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		// Locked before the check below, so a restore that reads this
		// backup at the same time is seen by it or sees the backup gone.
		if _, err := q.LockBlockVolumeSnapshot(ctx, LockBlockVolumeSnapshotParams{ID: id, WorkspaceID: uuid.UUID(workspace)}); errors.Is(err, pgx.ErrNoRows) {
			return apitypes.Missing(ErrNotFound, "backup %s", id)
		} else if err != nil {
			return err
		}
		n, err := q.MarkBlockVolumeSnapshotDeleting(ctx, MarkBlockVolumeSnapshotDeletingParams{ID: id, WorkspaceID: uuid.UUID(workspace)})
		if err != nil {
			return err
		}
		if n == 0 {
			rows, err := q.ListBlockVolumeSnapshots(ctx, ListBlockVolumeSnapshotsParams{WorkspaceID: uuid.UUID(workspace), ID: &id, MaxRows: 1})
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				return apitypes.Missing(ErrNotFound, "backup %s", id)
			}
			return conflict("a database is being restored from backup %s", id)
		}
		return database.Notify(ctx, tx, database.ChannelBlockVolume, id.String())
	})
	if err != nil {
		return fmt.Errorf("delete block volume snapshot: %w", err)
	}
	return nil
}

func (s *Storage) ExpireDatabaseBackups(ctx context.Context, tx pgx.Tx, database uuid.UUID) error {
	if err := s.queries.WithTx(tx).ExpireDatabaseBackups(ctx, database); err != nil {
		return fmt.Errorf("expire the backups of database %s: %w", database, err)
	}
	return wakeBlockVolumes(ctx, tx, database)
}

func (s *Storage) KeepLatestDatabaseBackup(ctx context.Context, tx pgx.Tx, database uuid.UUID) (*uuid.UUID, error) {
	kept, err := s.queries.WithTx(tx).ExpireDatabaseBackupsButLatest(ctx, database)
	if err != nil {
		return nil, fmt.Errorf("expire the backups of database %s but the latest: %w", database, err)
	}
	if err := wakeBlockVolumes(ctx, tx, database); err != nil {
		return nil, err
	}
	if len(kept) == 0 {
		return nil, nil
	}
	return &kept[0], nil
}

func wakeBlockVolumes(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	return database.Notify(ctx, tx, database.ChannelBlockVolume, id.String())
}

func (s *Storage) ExpireSupersededDatabaseBackups(ctx context.Context, databases []uuid.UUID, keep int) (int, error) {
	if len(databases) == 0 {
		return 0, nil
	}
	n, err := s.queries.ExpireSupersededBackups(ctx, ExpireSupersededBackupsParams{Databases: databases, Keep: arith.ClampInt32(int64(keep))})
	if err != nil {
		return 0, fmt.Errorf("expire superseded database backups: %w", err)
	}
	return int(n), nil
}

func (s *Storage) actuateSnapshots(ctx context.Context, conn *pgxpool.Conn, logger *slog.Logger, out *BlockVolumePass) error {
	q := New(conn)
	if err := q.ExpireBlockVolumeSnapshots(ctx); err != nil {
		return fmt.Errorf("expire block volume snapshots: %w", err)
	}
	var after uuid.UUID
	for ctx.Err() == nil {
		rows, err := q.ActiveBlockVolumeSnapshots(ctx, ActiveBlockVolumeSnapshotsParams{After: after, MaxRows: blockBatch})
		if err != nil {
			return fmt.Errorf("read active block volume snapshots: %w", err)
		}
		groups := map[string][]ActiveBlockVolumeSnapshotsRow{}
		var order []blockGroup
		for _, r := range rows {
			g := blockGroup{connection: r.ConnectionID, region: r.Region}
			if _, seen := groups[g.key()]; !seen {
				order = append(order, g)
			}
			groups[g.key()] = append(groups[g.key()], r)
		}
		for _, g := range order {
			if s.blockPaused(g) {
				continue
			}
			p := &snapshotPass{s: s, db: conn, q: q, logger: logger, client: s.blockClient(g), out: out, byID: map[string]ec2types.Snapshot{}, byRow: map[string]ec2types.Snapshot{}}
			p.run(ctx, logger, g, groups[g.key()])
		}
		if len(rows) < blockBatch {
			return nil
		}
		after = rows[len(rows)-1].ID
	}
	return nil
}

func (p *snapshotPass) run(ctx context.Context, logger *slog.Logger, g blockGroup, rows []ActiveBlockVolumeSnapshotsRow) {
	paused := func(err error) bool {
		_, pause, _ := blockWaitOf(err)
		if pause {
			p.s.pauseBlock(g)
		}
		return pause
	}
	if err := p.observe(ctx, rows); err != nil {
		if ctx.Err() == nil && !paused(err) {
			logger.WarnContext(ctx, "observe block volume snapshots", "account", g.key(), "snapshots", len(rows), "error", err)
		}
		return
	}
	for _, r := range rows {
		err := p.step(ctx, r)
		switch {
		case err == nil:
		case ctx.Err() != nil || paused(err):
			return
		default:
			logger.WarnContext(ctx, "block volume snapshot step", "snapshot", r.ID.String(), "state", r.State, "error", err)
		}
	}
}

type snapshotPass struct {
	s      *Storage
	db     *pgxpool.Conn
	q      *Queries
	logger *slog.Logger
	client *ec2.Client
	out    *BlockVolumePass
	byID   map[string]ec2types.Snapshot
	byRow  map[string]ec2types.Snapshot
}

func (p *snapshotPass) observe(ctx context.Context, rows []ActiveBlockVolumeSnapshotsRow) error {
	var ids, tagged []string
	for _, r := range rows {
		if r.Ec2SnapshotID != nil {
			ids = append(ids, *r.Ec2SnapshotID)
		} else {
			tagged = append(tagged, r.ID.String())
		}
	}
	for _, lookup := range []struct {
		values  []string
		filters func([]string) []ec2types.Filter
		keep    func(ec2types.Snapshot)
	}{
		{ids, func(chunk []string) []ec2types.Filter {
			return []ec2types.Filter{{Name: aws.String("snapshot-id"), Values: chunk}}
		}, func(snapshot ec2types.Snapshot) { p.byID[aws.ToString(snapshot.SnapshotId)] = snapshot }},
		{tagged, func(chunk []string) []ec2types.Filter { return p.s.blockTagFilters(tagBlockSnapshot, chunk) },
			func(snapshot ec2types.Snapshot) { p.byRow[tagValue(snapshot.Tags, tagBlockSnapshot)] = snapshot }},
	} {
		for chunk := range slices.Chunk(lookup.values, blockFilterValues) {
			pages := ec2.NewDescribeSnapshotsPaginator(p.client, &ec2.DescribeSnapshotsInput{OwnerIds: []string{"self"}, Filters: lookup.filters(chunk)})
			for pages.HasMorePages() {
				page, err := pages.NextPage(ctx)
				if err != nil {
					return fmt.Errorf("describe snapshots: %w", err)
				}
				for _, snapshot := range page.Snapshots {
					lookup.keep(snapshot)
				}
			}
		}
	}
	return nil
}

// record wakes the database's owner, whose upgrade waits for its backup.
func (p *snapshotPass) record(ctx context.Context, r ActiveBlockVolumeSnapshotsRow, change func(*Queries) error) error {
	return pgx.BeginFunc(ctx, p.db, func(tx pgx.Tx) error {
		if err := change(p.q.WithTx(tx)); err != nil || r.DatabaseID == nil {
			return err
		}
		return database.Notify(ctx, tx, database.ChannelDatabase, r.DatabaseID.String())
	})
}

func (p *snapshotPass) finish(ctx context.Context, r ActiveBlockVolumeSnapshotsRow, state BlockVolumeSnapshotState, bytes, dataBytes *int64) error {
	if err := p.record(ctx, r, func(q *Queries) error {
		return q.FinishBlockVolumeSnapshot(ctx, FinishBlockVolumeSnapshotParams{ID: r.ID, ToState: string(state), Bytes: bytes, DataBytes: dataBytes})
	}); err != nil {
		return fmt.Errorf("finish block volume snapshot %s: %w", r.ID, err)
	}
	p.out.Moved++
	p.out.More = true
	return nil
}

func (p *snapshotPass) unseen(ctx context.Context, r ActiveBlockVolumeSnapshotsRow) error {
	overdue, err := p.q.NoteBlockVolumeSnapshotUnseen(ctx, NoteBlockVolumeSnapshotUnseenParams{
		ID: r.ID, GraceSeconds: p.s.config.BlockVolumes.BlockedGrace.Seconds(),
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("record unseen snapshot %s: %w", r.ID, err)
	case overdue:
		p.logger.WarnContext(ctx, "block volume snapshot failed: EC2 no longer lists it", "snapshot", r.ID.String(), "ec2_snapshot", *r.Ec2SnapshotID)
		return p.finish(ctx, r, BlockVolumeSnapshotFailed, nil, nil)
	case !r.Blocked:
		p.logger.InfoContext(ctx, "block volume snapshot waits: EC2 does not list it", "snapshot", r.ID.String(), "ec2_snapshot", *r.Ec2SnapshotID)
	}
	return nil
}

func (p *snapshotPass) step(ctx context.Context, r ActiveBlockVolumeSnapshotsRow) error {
	tagged, found := p.byRow[r.ID.String()]
	if BlockVolumeSnapshotState(r.State) == BlockVolumeSnapshotDeleting {
		id := r.Ec2SnapshotID
		if id == nil && found {
			id = tagged.SnapshotId
		}
		if id != nil {
			_, err := p.client.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: id})
			var api smithy.APIError
			if err != nil && (!errors.As(err, &api) || api.ErrorCode() != "InvalidSnapshot.NotFound") {
				return fmt.Errorf("delete snapshot: %w", err)
			}
		}
		billed, err := billing.Billed(ctx, p.db, billing.StoredDatabaseBackup, r.ID)
		if err != nil || !billed {
			return err
		}
		if err := p.q.DeleteBlockVolumeSnapshotRow(ctx, r.ID); err != nil {
			return fmt.Errorf("remove block volume snapshot %s: %w", r.ID, err)
		}
		p.out.Moved++
		return nil
	}
	if r.Ec2SnapshotID != nil {
		snapshot, seen := p.byID[*r.Ec2SnapshotID]
		switch {
		case !seen:
			return p.unseen(ctx, r)
		case snapshot.State == ec2types.SnapshotStateCompleted:
			return p.finish(ctx, r, BlockVolumeSnapshotReady, new(int64(aws.ToInt32(snapshot.VolumeSize))<<30), snapshot.FullSnapshotSizeInBytes)
		case snapshot.State == ec2types.SnapshotStateError:
			return p.finish(ctx, r, BlockVolumeSnapshotFailed, nil, nil)
		}
		return nil
	}
	created := tagged.SnapshotId
	switch {
	case found:
	case r.Ec2VolumeID == nil || r.VolumeState == nil || BlockVolumeState(*r.VolumeState) == BlockVolumeLost:
		return p.finish(ctx, r, BlockVolumeSnapshotFailed, nil, nil)
	case !r.VolumeFree && BlockVolumeSnapshotKind(r.Kind).needsFreeVolume():
		return nil
	default:
		out, err := p.client.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{
			VolumeId: r.Ec2VolumeID, TagSpecifications: p.s.blockTags(ec2types.ResourceTypeSnapshot, tagBlockSnapshot, r.ID, r.WorkspaceID, r.DatabaseID),
		})
		if _, _, refused := blockRefusal(err); refused {
			if _, _, waits := blockWaitOf(err); !waits {
				return p.finish(ctx, r, BlockVolumeSnapshotFailed, nil, nil)
			}
		}
		if err != nil {
			return fmt.Errorf("create snapshot: %w", err)
		}
		created = out.SnapshotId
	}
	if err := p.record(ctx, r, func(q *Queries) error {
		return q.RecordBlockVolumeSnapshotID(ctx, RecordBlockVolumeSnapshotIDParams{ID: r.ID, Ec2SnapshotID: created})
	}); err != nil {
		return fmt.Errorf("record snapshot of %s: %w", r.ID, err)
	}
	p.out.More = true
	return nil
}
