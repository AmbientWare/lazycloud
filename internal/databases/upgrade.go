package databases

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

func (c cluster) notUpgrading() error {
	if c.root.UpgradeTo == nil {
		return nil
	}
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
		"the database is moving to %s %d; try again once it has", c.root.Engine, *c.root.UpgradeTo)}
}

// startUpgrade stops every node, so the backup that follows holds every
// commit and the standby cannot be promoted onto data of the old version.
func (d *Databases) startUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, to int32) error {
	from, p := c.root.MajorVersion, c.primary
	if to == from {
		return nil
	}
	_, err := engineAt(apitypes.DatabaseEngine(c.root.Engine), to)
	switch {
	case errors.Is(err, ErrNoEngineImage):
		return apitypes.Invalid("the platform does not run %s %d", c.root.Engine, to)
	case err != nil:
		return err
	case to < from:
		return apitypes.Invalid("a database's version only goes up; this one runs %s %d", c.root.Engine, from)
	case c.root.ResizeTo != nil:
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the database is changing size; change its version once it has"}
	case p.active() && (!p.Serving || Role(p.ReportedRole) != RolePrimary):
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the database is not ready; change its version once it is, or while it is stopped"}
	}
	if err := billing.AdmitDatabase(ctx, tx, billing.DatabaseRequest{Workspace: c.root.WorkspaceID, Database: &c.root.ID}); err != nil {
		return err
	}
	start := StartUpgradeParams{ID: c.root.ID, UpgradeTo: to}
	if p.BlockVolumeID != nil {
		backup, err := d.storage.RequestBlockVolumeSnapshot(ctx, tx, storage.BlockVolumeSnapshotRequest{
			Volume: *p.BlockVolumeID, Kind: storage.BlockVolumeSnapshotUpgrade,
		})
		if errors.Is(err, storage.ErrBlockVolumeNotSnapshottable) {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the database has not started yet; change its version once it has"}
		}
		if err != nil {
			return err
		}
		start.BackupID = &backup
	}
	if err := d.stopNodes(ctx, tx, q, c); err != nil {
		return err
	}
	if err := q.StartUpgrade(ctx, start); err != nil {
		return fmt.Errorf("record the upgrade: %w", err)
	}
	return nil
}

func (d *Databases) upgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) (bool, error) {
	if c.root.UpgradeTo == nil {
		return false, nil
	}
	from, to, p := *c.root.UpgradeFrom, *c.root.UpgradeTo, c.primary
	switch {
	case c.root.MajorVersion != to:
		if p.BlockVolumeID != nil {
			backup, err := q.UpgradeBackup(ctx, c.root.ID)
			switch {
			case errors.Is(err, pgx.ErrNoRows) || err == nil && backup.Failed:
				return true, d.runAt(ctx, tx, q, c, from, "the backup that comes before the change failed")
			case err != nil:
				return false, fmt.Errorf("read the backup of database %s before its upgrade: %w", c.root.ID, err)
			case !backup.Taken:
				return false, nil
			}
		}
		if err := d.deployAt(ctx, tx, q, &c, to); err != nil {
			return false, err
		}
		return true, control.SetDatabaseWorkload(ctx, tx, c.workspace(), control.WorkloadID(p.WorkloadID), control.WorkloadActive)
	case p.Unconverted:
		return true, d.runAt(ctx, tx, q, c, from, fmt.Sprintf(
			"%s %d could not convert the data, so the database runs %s %d as before; its logs say why", c.root.Engine, to, c.root.Engine, from))
	case p.StartFailures >= execution.StartFailureLimit:
		return true, d.endUpgrade(ctx, q, c, fmt.Sprintf("the database did not start on %s %d; the backup taken before holds its data", c.root.Engine, to))
	case p.Serving && p.Current && Role(p.ReportedRole) == RolePrimary:
		if err := d.endUpgrade(ctx, q, c, ""); err != nil {
			return false, err
		}
		return true, d.startNodes(ctx, tx, c)
	}
	return false, nil
}

// runAt ends an upgrade that did not happen. The nodes stay stopped when
// the platform no longer runs the version the database came from.
func (d *Databases) runAt(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, from int32, failure string) error {
	if err := d.endUpgrade(ctx, q, c, failure); err != nil {
		return err
	}
	if _, err := engineAt(apitypes.DatabaseEngine(c.root.Engine), from); errors.Is(err, ErrNoEngineImage) {
		if err := q.SetMajorVersion(ctx, SetMajorVersionParams{ID: c.root.ID, MajorVersion: from}); err != nil {
			return fmt.Errorf("set the version of database %s: %w", c.root.ID, err)
		}
		return nil
	}
	if err := d.deployAt(ctx, tx, q, &c, from); err != nil {
		return err
	}
	return d.startNodes(ctx, tx, c)
}

func (d *Databases) deployAt(ctx context.Context, tx pgx.Tx, q *Queries, c *cluster, major int32) error {
	if err := q.SetMajorVersion(ctx, SetMajorVersionParams{ID: c.root.ID, MajorVersion: major}); err != nil {
		return fmt.Errorf("set the version of database %s: %w", c.root.ID, err)
	}
	c.root.MajorVersion = major
	for _, n := range c.nodes() {
		size, err := sizeNamed(n.Size)
		if err != nil {
			return err
		}
		if err := d.deployNode(ctx, tx, *c, n, size); err != nil {
			return err
		}
	}
	return nil
}

func (d *Databases) endUpgrade(ctx context.Context, q *Queries, c cluster, failure string) error {
	if err := q.EndUpgrade(ctx, EndUpgradeParams{ID: c.root.ID, Failure: failure}); err != nil {
		return fmt.Errorf("end the upgrade of database %s: %w", c.root.ID, err)
	}
	return nil
}
