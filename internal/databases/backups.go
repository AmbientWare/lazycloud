package databases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type (
	Backup     = storage.BlockVolumeSnapshot
	BackupPage = storage.BlockVolumeSnapshotPage
)

const passBatch = 100

func (d *Databases) CreateBackup(ctx context.Context, workspace identity.WorkspaceID, id ID) (Backup, error) {
	var backup uuid.UUID
	err := d.change(ctx, workspace, id, "back up", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		if c := (cluster{root: row}); c.upgrading() && !c.failed() {
			return c.notUpgrading()
		}
		primary, err := q.DatabasePrimary(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("read the database's primary: %w", err)
		}
		if primary.BlockVolumeID == nil {
			return apitypes.Invalid("a cache keeps no data to back up")
		}
		busy, err := q.BackupInProgress(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("read backups in progress: %w", err)
		}
		if busy {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "a backup of this database is already being taken"}
		}
		backup, err = d.storage.RequestBlockVolumeSnapshot(ctx, tx, storage.BlockVolumeSnapshotRequest{
			Volume: *primary.BlockVolumeID, Kind: storage.BlockVolumeSnapshotManual,
		})
		return err
	})
	if err != nil {
		return Backup{}, err
	}
	return d.storage.GetBlockVolumeSnapshot(ctx, workspace, backup)
}

func (d *Databases) GetBackup(ctx context.Context, workspace identity.WorkspaceID, backup uuid.UUID) (Backup, error) {
	return d.storage.GetBlockVolumeSnapshot(ctx, workspace, backup)
}

func (d *Databases) ListBackups(ctx context.Context, workspace identity.WorkspaceID, of *ID, cursor string, limit int) (BackupPage, error) {
	return d.storage.ListBlockVolumeSnapshots(ctx, workspace, (*uuid.UUID)(of), cursor, limit)
}

func (d *Databases) DeleteBackup(ctx context.Context, workspace identity.WorkspaceID, backup uuid.UUID) error {
	return d.storage.DeleteBlockVolumeSnapshot(ctx, workspace, backup)
}

type Pass struct {
	Announced int
	Requested int
	Expired   int
}

// TakeBackups asks storage for a backup of every serving durable database
// whose latest is older than Config.BackupEvery. Each request runs under its database's row
// lock and reads again there whether one is still due, which holds two
// invariants however many schedulers run: a database is asked for one
// backup per interval, and for none after its deletion. The pass holds no
// session lock, so it never keeps one connection while it waits for another.
func (d *Databases) TakeBackups(ctx context.Context, logger *slog.Logger) (Pass, error) {
	var out Pass
	var after uuid.UUID
	for ctx.Err() == nil {
		due, err := d.queries.DatabasesDueForBackup(ctx, d.due(after, nil))
		if err != nil {
			return out, fmt.Errorf("read databases due for backup: %w", err)
		}
		for _, row := range due {
			requested, err := d.takeBackup(ctx, row)
			switch {
			case err == nil && requested:
				out.Requested++
			case err == nil:
			case ctx.Err() != nil:
				return out, ctx.Err()
			default:
				logger.WarnContext(ctx, "requesting a database's backup failed", "database", row.ID.String(), "error", err)
			}
		}
		if len(due) < passBatch {
			break
		}
		after = due[len(due)-1].ID
	}
	keeps := map[uuid.UUID]int{}
	after = uuid.Nil
	for ctx.Err() == nil {
		superseded, err := d.queries.DatabasesWithSupersededBackups(ctx, DatabasesWithSupersededBackupsParams{
			After: after, StartFailureLimit: execution.StartFailureLimit, MaxRows: passBatch,
		})
		if err != nil {
			return out, fmt.Errorf("read databases with superseded backups: %w", err)
		}
		byKeep := map[int][]uuid.UUID{}
		for _, row := range superseded {
			keep, known := keeps[row.WorkspaceID]
			if !known {
				if keep, err = billing.DatabaseBackups(ctx, d.pool, row.WorkspaceID); err != nil {
					logger.WarnContext(ctx, "reading the backups a plan keeps failed", "workspace", row.WorkspaceID.String(), "error", err)
				}
				keeps[row.WorkspaceID] = keep
			}
			if keep > 0 {
				byKeep[keep] = append(byKeep[keep], row.ID)
			}
		}
		for keep, databases := range byKeep {
			expired, err := d.storage.ExpireSupersededDatabaseBackups(ctx, databases, keep)
			if err != nil {
				return out, err
			}
			out.Expired += expired
		}
		if len(superseded) < passBatch {
			break
		}
		after = superseded[len(superseded)-1].ID
	}
	return out, nil
}

func (d *Databases) due(after uuid.UUID, only *uuid.UUID) DatabasesDueForBackupParams {
	return DatabasesDueForBackupParams{
		After: after, OnlyID: only, EverySeconds: d.config.BackupEvery.Seconds(), RetrySeconds: d.config.BackupRetry.Seconds(), MaxRows: passBatch,
	}
}

func (d *Databases) takeBackup(ctx context.Context, due DatabasesDueForBackupRow) (bool, error) {
	requested := false
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		q := d.queries.WithTx(tx)
		row, err := q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: due.WorkspaceID, ID: due.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock database: %w", err)
		}
		still, err := q.DatabasesDueForBackup(ctx, d.due(uuid.Nil, &row.ID))
		if err != nil {
			return fmt.Errorf("read whether the backup is still due: %w", err)
		}
		if len(still) == 0 {
			return nil
		}
		primary, err := q.DatabasePrimary(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("read the database's primary: %w", err)
		}
		if primary.BlockVolumeID == nil {
			return nil
		}
		_, err = d.storage.RequestBlockVolumeSnapshot(ctx, tx, storage.BlockVolumeSnapshotRequest{
			Volume: *primary.BlockVolumeID, Kind: storage.BlockVolumeSnapshotScheduled,
		})
		if errors.Is(err, storage.ErrBlockVolumeNotSnapshottable) {
			return nil
		}
		requested = err == nil
		return err
	})
	return requested, err
}

// AnnounceStatus derives every live database's status and, where it differs
// from the one last announced, records it and notifies Channel, which also
// publishes the change to the workspace's listeners. The update that
// records a status changes a row only when the status differs, which holds
// the invariant that each change is announced once however many schedulers
// run.
func (d *Databases) AnnounceStatus(ctx context.Context, logger *slog.Logger) (Pass, error) {
	var out Pass
	var after uuid.UUID
	for ctx.Err() == nil {
		rows, err := d.queries.AllDatabaseFacts(ctx, AllDatabaseFactsParams{After: after, MaxRows: passBatch})
		if err != nil {
			return out, fmt.Errorf("read databases: %w", err)
		}
		statuses, err := d.statuses(ctx, rows)
		if err != nil {
			if ctx.Err() != nil {
				return out, fmt.Errorf("read database statuses: %w", err)
			}
			logger.WarnContext(ctx, "reading database statuses failed", "databases", len(rows), "error", err)
			statuses = nil
		}
		for n, status := range statuses {
			f := rows[n]
			announced, err := d.announce(ctx, f, status)
			switch {
			case err == nil && announced:
				out.Announced++
			case err == nil:
			case ctx.Err() != nil:
				return out, fmt.Errorf("announce database %s: %w", f.ID, err)
			default:
				logger.WarnContext(ctx, "announcing a database's status failed", "database", f.ID.String(), "error", err)
			}
		}
		if len(rows) < passBatch {
			break
		}
		after = rows[len(rows)-1].ID
	}
	return out, nil
}

func (d *Databases) announce(ctx context.Context, f DatabaseFact, status Status) (bool, error) {
	if string(status.Phase) == f.AnnouncedPhase && string(status.Reason) == f.AnnouncedReason {
		return false, nil
	}
	var changed bool
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		n, err := d.queries.WithTx(tx).AnnounceStatus(ctx, AnnounceStatusParams{ID: f.ID, Phase: string(status.Phase), Reason: string(status.Reason)})
		if err != nil {
			return err
		}
		if changed = n > 0; !changed {
			return nil
		}
		return database.Notify(ctx, tx, Channel, f.ID.String())
	})
	if err != nil {
		return false, fmt.Errorf("announce status of database %s: %w", f.ID, err)
	}
	return changed, nil
}
