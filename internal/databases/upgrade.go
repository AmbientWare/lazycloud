package databases

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type upgradeStep string

const (
	upgradePrepare upgradeStep = "prepare"
	upgradeBackUp  upgradeStep = "back_up"
	upgradeConvert upgradeStep = "convert"
)

// The database is down while its backup is asked for.
const upgradeBackupLimit = 15 * time.Minute

func (c cluster) upgrading() bool { return c.root.UpgradeTo != nil }

// stuck reports whether the disk went to the new version, which has not
// started. The upgrade stays recorded until it does or gives the disk back.
func (c cluster) stuck() bool { return c.upgrading() && c.root.UpgradeFailure != "" }

func (c cluster) notUpgrading() error {
	switch {
	case !c.upgrading():
		return nil
	case c.stuck():
		return &apitypes.Error{Code: apitypes.Conflict, Message: c.root.UpgradeFailure}
	}
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
		"the database is moving to %s %d; try again once it has", c.root.Engine, *c.root.UpgradeTo)}
}

func (d *Databases) startUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, to int32) error {
	from, p := c.root.MajorVersion, c.primary
	if to == from {
		return nil
	}
	next, err := engineAt(apitypes.DatabaseEngine(c.root.Engine), to)
	switch {
	case errors.Is(err, ErrNoEngineImage):
		return apitypes.Invalid("the platform does not run %s %d", c.root.Engine, to)
	case err != nil:
		return err
	case to < from:
		return apitypes.Invalid("a database's version only goes up; this one runs %s %d", c.root.Engine, from)
	case c.root.ResizeTo != nil:
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the database is changing size; change its version once it has"}
	case p.active() && !p.leading():
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the database is not ready; change its version once it is, or while it is stopped"}
	}
	var old engine
	prepare := next.name == apitypes.Postgres
	if prepare {
		if old, err = runnableEngine(c.root.Engine, from); err != nil {
			return err
		}
	}
	if err := billing.AdmitDatabase(ctx, tx, billing.DatabaseRequest{Workspace: c.root.WorkspaceID, Database: &c.root.ID}); err != nil {
		return err
	}
	if err := d.stopNodes(ctx, tx, q, c); err != nil {
		return err
	}
	if err := q.StartUpgrade(ctx, StartUpgradeParams{ID: c.root.ID, UpgradeTo: to, Step: string(upgradePrepare)}); err != nil {
		return fmt.Errorf("record the upgrade: %w", err)
	}
	if !prepare {
		return d.backUpForUpgrade(ctx, tx, q, c)
	}
	old.upgrades = true
	return d.runPrimary(ctx, tx, c, old)
}

func (d *Databases) runPrimary(ctx context.Context, tx pgx.Tx, c cluster, e engine) error {
	size, err := sizeNamed(c.primary.Size)
	if err != nil {
		return err
	}
	release, err := control.DeployDatabase(ctx, tx, c.workspace(), e.spec(c.primary.WorkloadName, size, Mode(c.root.Mode) == ModeDurable))
	if err != nil {
		return err
	}
	if err := execution.ForgetStartFailures(ctx, tx, release.Release.Id); err != nil {
		return err
	}
	return control.SetDatabaseWorkload(ctx, tx, c.workspace(), control.WorkloadID(c.primary.WorkloadID), control.WorkloadActive)
}

func (d *Databases) backUpForUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	if err := control.SetDatabaseWorkload(ctx, tx, c.workspace(), control.WorkloadID(c.primary.WorkloadID), control.WorkloadStopped); err != nil {
		return err
	}
	step := SetUpgradeStepParams{ID: c.root.ID, Step: string(upgradeBackUp)}
	if c.primary.BlockVolumeID != nil {
		backup, err := d.storage.RequestBlockVolumeSnapshot(ctx, tx, storage.BlockVolumeSnapshotRequest{
			Volume: *c.primary.BlockVolumeID, Kind: storage.BlockVolumeSnapshotUpgrade,
		})
		if errors.Is(err, storage.ErrBlockVolumeNotSnapshottable) {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the database has not started yet; change its version once it has"}
		}
		if err != nil {
			return err
		}
		step.BackupID = &backup
	}
	if err := q.SetUpgradeStep(ctx, step); err != nil {
		return fmt.Errorf("record the upgrade's backup: %w", err)
	}
	return nil
}

func (d *Databases) upgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) (bool, error) {
	from, to, p := *c.root.UpgradeFrom, *c.root.UpgradeTo, c.primary
	if storage.BlockVolumeState(p.VolumeState) == storage.BlockVolumeLost {
		return true, d.endUpgrade(ctx, tx, q, c, c.root.MajorVersion, ErrVolumeLost.Error())
	}
	serves := p.leading() && p.Current
	switch step := upgradeStep(*c.root.UpgradeStep); step {
	case upgradePrepare:
		switch {
		case serves:
			return true, d.backUpForUpgrade(ctx, tx, q, c)
		case p.Unconverted || p.GaveUp:
			return true, d.abandonUpgrade(ctx, tx, q, c, "the database could not be prepared for it; its logs say why")
		}
	case upgradeBackUp:
		if p.Running || c.standby != nil && c.standby.Running {
			return false, nil
		}
		return d.convert(ctx, tx, q, c, to)
	case upgradeConvert:
		switch {
		case serves:
			return true, d.endUpgrade(ctx, tx, q, c, to, "")
		case p.Unconverted:
			return true, d.abandonUpgrade(ctx, tx, q, c, fmt.Sprintf("%s %d could not convert the data; the database's logs say why", c.root.Engine, to))
		case p.GaveUp && !p.DiskTaken:
			return true, d.abandonUpgrade(ctx, tx, q, c, fmt.Sprintf("the database could not be started on %s %d", c.root.Engine, to))
		case p.GaveUp && !c.stuck():
			if err := q.NoteUpgradeFailure(ctx, NoteUpgradeFailureParams{ID: c.root.ID, Failure: fmt.Sprintf(
				"the database does not start on %s %d; its logs say why, and the backup taken before the change holds its data on %s %d",
				c.root.Engine, to, c.root.Engine, from)}); err != nil {
				return false, fmt.Errorf("record that database %s does not start: %w", c.root.ID, err)
			}
			return true, nil
		}
	default:
		return false, fmt.Errorf("database %s is at the unknown upgrade step %q", c.root.ID, step)
	}
	return false, nil
}

func (d *Databases) convert(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, to int32) (bool, error) {
	if c.primary.BlockVolumeID != nil {
		var taken, ok bool
		if id := c.root.UpgradeBackupID; id != nil {
			var err error
			if taken, ok, err = d.storage.AwaitBlockVolumeSnapshot(ctx, tx, *id, upgradeBackupLimit); err != nil {
				return false, err
			}
		}
		switch {
		case !ok:
			return true, d.abandonUpgrade(ctx, tx, q, c, "the backup that comes before it failed")
		case !taken:
			return false, nil
		}
	}
	e, err := engineAt(apitypes.DatabaseEngine(c.root.Engine), to)
	if errors.Is(err, ErrNoEngineImage) {
		return true, d.abandonUpgrade(ctx, tx, q, c, fmt.Sprintf("the platform no longer runs %s %d", c.root.Engine, to))
	}
	if err != nil {
		return false, err
	}
	if err := q.ConvertUpgrade(ctx, ConvertUpgradeParams{ID: c.root.ID, Step: string(upgradeConvert)}); err != nil {
		return false, fmt.Errorf("record the conversion of database %s: %w", c.root.ID, err)
	}
	return true, d.runPrimary(ctx, tx, c, e)
}

func (d *Databases) abandonUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, why string) error {
	from := *c.root.UpgradeFrom
	return d.endUpgrade(ctx, tx, q, c, from, fmt.Sprintf("%s, so it stays on %s %d", why, c.root.Engine, from))
}

func (d *Databases) endUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, version int32, failure string) error {
	if err := q.EndUpgrade(ctx, EndUpgradeParams{ID: c.root.ID, MajorVersion: version, Failure: failure}); err != nil {
		return fmt.Errorf("end the upgrade of database %s: %w", c.root.ID, err)
	}
	c.root.MajorVersion = version
	if _, err := engineAt(apitypes.DatabaseEngine(c.root.Engine), version); errors.Is(err, ErrNoEngineImage) {
		return d.stopNodes(ctx, tx, q, c)
	}
	return d.runNodes(ctx, tx, c)
}

func (d *Databases) runNodes(ctx context.Context, tx pgx.Tx, c cluster) error {
	for _, n := range c.nodes() {
		size, err := sizeNamed(n.Size)
		if err != nil {
			return err
		}
		if err := d.deployNode(ctx, tx, c, n, size); err != nil {
			return err
		}
		if n.active() {
			continue
		}
		if err := d.startNode(ctx, tx, c, n); err != nil {
			return err
		}
	}
	return nil
}

// requestFinalBackup keeps the backup from before an upgrade while the
// volume may be half converted.
func (d *Databases) requestFinalBackup(ctx context.Context, tx pgx.Tx, c cluster) (uuid.UUID, error) {
	if c.upgrading() && upgradeStep(*c.root.UpgradeStep) == upgradeConvert && c.root.UpgradeBackupID != nil && !c.primary.leading() {
		kept, err := d.storage.MakeDatabaseBackupFinal(ctx, tx, *c.root.UpgradeBackupID)
		if kept || err != nil {
			return *c.root.UpgradeBackupID, err
		}
	}
	return d.storage.RequestBlockVolumeSnapshot(ctx, tx, storage.BlockVolumeSnapshotRequest{
		Volume: *c.primary.BlockVolumeID, Kind: storage.BlockVolumeSnapshotFinal,
	})
}
