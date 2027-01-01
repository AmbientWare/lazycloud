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
	// upgradePrepare runs the old version once more, which copies its
	// programs to the disk for the conversion.
	upgradePrepare upgradeStep = "prepare"
	upgradeBackUp  upgradeStep = "back_up"
	upgradeConvert upgradeStep = "convert"
	// upgradeFailed is a stopped database whose disk went to the new version,
	// which does not serve. Starting it goes on with the upgrade.
	upgradeFailed upgradeStep = "failed"
)

// The database is down while its backup is asked for.
const upgradeBackupLimit = 15 * time.Minute

func (c cluster) upgrading() bool { return c.root.UpgradeTo != nil }

func (c cluster) upgradeAt(steps ...upgradeStep) bool {
	for _, step := range steps {
		if c.upgrading() && upgradeStep(*c.root.UpgradeStep) == step {
			return true
		}
	}
	return false
}

func (c cluster) failed() bool { return c.upgradeAt(upgradeFailed) }

func (c cluster) notUpgrading() error {
	switch {
	case !c.upgrading():
		return nil
	case c.failed():
		return &apitypes.Error{Code: apitypes.Conflict, Message: c.root.UpgradeFailure}
	}
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
		"the database is moving to %s %d; try again once it has, or stop it to end the upgrade", c.root.Engine, *c.root.UpgradeTo)}
}

func (d *Databases) startUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, to int32) error {
	from, p := c.root.MajorVersion, c.primary
	if to == from {
		return nil
	}
	next, err := d.config.Images.at(apitypes.DatabaseEngine(c.root.Engine), to)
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
		if old, err = d.runnableEngine(c.root.Engine, from); err != nil {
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
	if err := d.stopNodes(ctx, tx, q, c); err != nil {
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
		return true, d.endUpgrade(ctx, tx, q, c, upgradeEnd{
			version: c.root.MajorVersion, failure: ErrVolumeLost.Error(), run: p.active() || c.upgradeAt(upgradeBackUp),
		})
	}
	serves := p.leading() && p.Current
	switch step := upgradeStep(*c.root.UpgradeStep); step {
	case upgradePrepare:
		switch {
		case serves:
			return true, d.backUpForUpgrade(ctx, tx, q, c)
		case p.Unconverted || p.GaveUp:
			return true, d.abandonUpgrade(ctx, tx, q, c, fmt.Sprintf(
				"%s %d did not get ready for it; the database's logs say why", c.root.Engine, from))
		}
	case upgradeBackUp:
		return d.convert(ctx, tx, q, c, to)
	case upgradeConvert, upgradeFailed:
		_, err := d.config.Images.at(apitypes.DatabaseEngine(c.root.Engine), to)
		stopped := !p.active() && !p.Running
		switch {
		case serves && err != nil:
			return false, err
		case serves:
			return true, d.endUpgrade(ctx, tx, q, c, upgradeEnd{version: to, run: p.active()})
		case stopped && (p.Unconverted || !p.DiskTaken):
			return true, d.endUpgrade(ctx, tx, q, c, upgradeEnd{version: from})
		case p.active() && p.Unconverted:
			return true, d.abandonUpgrade(ctx, tx, q, c, fmt.Sprintf(
				"%s %d could not convert the data; the database's logs say why", c.root.Engine, to))
		case step == upgradeFailed || p.Running:
			return false, nil
		case p.GaveUp && !p.DiskTaken:
			return true, d.abandonUpgrade(ctx, tx, q, c, fmt.Sprintf("the database could not be started on %s %d", c.root.Engine, to))
		case stopped:
			return true, d.failUpgrade(ctx, tx, q, c, "was stopped while it moved to %s %d. Start it to finish")
		case p.GaveUp:
			return true, d.failUpgrade(ctx, tx, q, c, "does not start on %s %d; its logs say why. Start it to try again")
		}
	default:
		return false, fmt.Errorf("database %s is at the unknown upgrade step %q", c.root.ID, step)
	}
	return false, nil
}

// An older server may start a database it does not know is being upgraded,
// and the backup waits for a stopped one.
func (d *Databases) convert(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, to int32) (bool, error) {
	taken := true
	if c.primary.BlockVolumeID != nil {
		ok := false
		if id := c.root.UpgradeBackupID; id != nil {
			var err error
			if taken, ok, err = d.storage.BlockVolumeSnapshotTaken(ctx, tx, *id, upgradeBackupLimit); err != nil {
				return false, err
			}
		}
		if !ok {
			return true, d.abandonUpgrade(ctx, tx, q, c, "the backup that comes before it could not be taken")
		}
	}
	running := false
	for _, n := range c.nodes() {
		if n.active() {
			return true, d.stopNodes(ctx, tx, q, c)
		}
		running = running || n.Running
	}
	if running || !taken {
		return false, nil
	}
	e, err := d.config.Images.at(apitypes.DatabaseEngine(c.root.Engine), to)
	if err != nil {
		return false, err
	}
	if c.primary.BlockVolumeID != nil {
		if err := d.storage.DropUntakenBlockVolumeSnapshots(ctx, tx, *c.primary.BlockVolumeID); err != nil {
			return false, err
		}
	}
	if err := q.ConvertUpgrade(ctx, ConvertUpgradeParams{ID: c.root.ID, Step: string(upgradeConvert)}); err != nil {
		return false, fmt.Errorf("record the conversion of database %s: %w", c.root.ID, err)
	}
	return true, d.runPrimary(ctx, tx, c, e)
}

func (d *Databases) failUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, format string) error {
	if err := d.stopNodes(ctx, tx, q, c); err != nil {
		return err
	}
	backup := ""
	if id := c.root.UpgradeBackupID; id != nil {
		_, ok, err := d.storage.BlockVolumeSnapshotTaken(ctx, tx, *id, upgradeBackupLimit)
		if err != nil {
			return err
		}
		if ok {
			backup = fmt.Sprintf(", or restore the backup of %s %d taken before the upgrade to a new database", c.root.Engine, *c.root.UpgradeFrom)
		}
	}
	err := q.FailUpgrade(ctx, FailUpgradeParams{ID: c.root.ID, Step: string(upgradeFailed),
		Failure: "the database " + fmt.Sprintf(format, c.root.Engine, *c.root.UpgradeTo) + backup})
	if err != nil {
		return fmt.Errorf("record the failed upgrade of database %s: %w", c.root.ID, err)
	}
	return nil
}

func (d *Databases) retryUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	e, err := d.runnableEngine(c.root.Engine, *c.root.UpgradeTo)
	if err != nil {
		return err
	}
	if err := q.RetryUpgrade(ctx, RetryUpgradeParams{ID: c.root.ID, Step: string(upgradeConvert)}); err != nil {
		return fmt.Errorf("retry the upgrade of database %s: %w", c.root.ID, err)
	}
	return d.runPrimary(ctx, tx, c, e)
}

func (d *Databases) abandonUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, why string) error {
	from, to := *c.root.UpgradeFrom, *c.root.UpgradeTo
	return d.endUpgrade(ctx, tx, q, c, upgradeEnd{version: from, run: true, failure: fmt.Sprintf(
		"the upgrade to %s %d did not happen and the database stays on %d: %s", c.root.Engine, to, from, why)})
}

type upgradeEnd struct {
	version int32
	failure string
	run     bool
}

func (d *Databases) endUpgrade(ctx context.Context, tx pgx.Tx, q *Queries, c cluster, end upgradeEnd) error {
	if id := c.root.UpgradeBackupID; id != nil {
		if err := d.storage.DropUntakenBlockVolumeSnapshot(ctx, tx, *id); err != nil {
			return err
		}
	}
	if err := q.EndUpgrade(ctx, EndUpgradeParams{ID: c.root.ID, MajorVersion: end.version, Failure: end.failure}); err != nil {
		return fmt.Errorf("end the upgrade of database %s: %w", c.root.ID, err)
	}
	c.root.MajorVersion = end.version
	if _, err := d.config.Images.at(apitypes.DatabaseEngine(c.root.Engine), end.version); errors.Is(err, ErrNoEngineImage) {
		return d.stopNodes(ctx, tx, q, c)
	}
	for _, n := range c.nodes() {
		size, err := sizeNamed(n.Size)
		if err != nil {
			return err
		}
		if !end.run {
			n.DesiredState = string(control.WorkloadStopped)
		}
		if err := d.deployNode(ctx, tx, c, n, size); err != nil {
			return err
		}
		if n.active() || !end.run {
			continue
		}
		if err := d.startNode(ctx, tx, c, n); err != nil {
			return err
		}
	}
	return nil
}

// stop ends an upgrade that has not given the disk to the new version. From
// then on a container may be converting the data, so the settle loop ends it
// once none runs.
func (d *Databases) stop(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	if c.upgradeAt(upgradePrepare, upgradeBackUp) {
		return d.endUpgrade(ctx, tx, q, c, upgradeEnd{version: *c.root.UpgradeFrom})
	}
	return d.stopNodes(ctx, tx, q, c)
}

// keepBackupFromBefore makes the upgrade's backup outlive a database deleted
// before its new version is known to serve. The disk may be half converted,
// or hold writes that backup does not, so the disk is backed up too.
func (d *Databases) keepBackupFromBefore(ctx context.Context, tx pgx.Tx, c cluster) (*uuid.UUID, error) {
	id := c.root.UpgradeBackupID
	if id == nil || !c.upgradeAt(upgradeConvert, upgradeFailed) {
		return nil, nil
	}
	kept, err := d.storage.MakeDatabaseBackupFinal(ctx, tx, *id)
	if err != nil || !kept {
		return nil, err
	}
	return id, nil
}
