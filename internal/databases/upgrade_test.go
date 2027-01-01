package databases_test

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

func (f *fixture) older(db databases.Database) (from, to int32) {
	f.t.Helper()
	to = int32(db.MajorVersion)
	dbtest.Exec(f.t, f.pool, "update databases set major_version = $2 where coalesce(replica_of, id) = $1", uuid.UUID(db.ID), to-1)
	return to - 1, to
}

func (n *node) fails(exit execution.ContainerExit) {
	n.f.t.Helper()
	_, err := n.f.execution.ApplyReport(n.f.t.Context(), n.engine.Host, execution.ContainerReport{
		Container: execution.ContainerID(n.engine.Container), Phase: execution.ReportExited, Exit: &exit, ObservedAt: time.Now(),
	})
	if err != nil {
		n.f.t.Fatal(err)
	}
	if n.engine.Durable {
		if err := n.f.storage.ReleaseBlockVolume(n.f.t.Context(), n.engine.Host, n.engine.Container, n.engine.Epoch); err != nil {
			n.f.t.Fatal(err)
		}
	}
	n.f.Passes()
}

func (n *node) crashes() {
	n.f.t.Helper()
	n.fails(execution.ContainerExit{Reason: execution.StopExited, ExitCode: new(1), Message: "the container exited with code 1"})
}

func (f *fixture) crashesUntilGivenUp(of databases.Node) *node {
	f.t.Helper()
	var last *node
	for range execution.StartFailureLimit {
		last = f.run(of)
		last.crashes()
	}
	return last
}

func (f *fixture) behind(engine apitypes.DatabaseEngine) (db databases.Database, n *node, from, to int32) {
	f.t.Helper()
	db = f.create(engine, false)
	n = f.run(f.nodes(db.ID)[0])
	n.asPrimary(false, false)
	from, to = f.older(db)
	return db, n, from, to
}

func (f *fixture) outOfDate() (p pair, from, to int32) {
	f.t.Helper()
	p = f.streaming(apitypes.Postgres)
	from, to = f.older(p.db)
	return p, from, to
}

func (n *node) givesBack() {
	n.f.t.Helper()
	n.fails(execution.ContainerExit{Reason: execution.StopExited, ExitCode: new(databases.UnconvertedExit)})
}

func (f *fixture) prepared(n *node) {
	f.t.Helper()
	f.End(n.engine)
	old := f.run(n.of)
	old.asPrimary(false, false)
	f.settle()
	f.End(old.engine)
}

func (f *fixture) converting(n *node) {
	f.t.Helper()
	f.prepared(n)
	f.Passes()
	f.settle()
}

func (f *fixture) upgradeStarts(db databases.Database) {
	f.t.Helper()
	n := f.run(f.nodes(db.ID)[0])
	n.asPrimary(false, false)
	_, to := f.older(db)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.End(n.engine)
}

func (f *fixture) script(id control.WorkloadID) string {
	f.t.Helper()
	return strings.Join(*f.releasedSpec(id).Pod.Command, " ")
}

func TestAnUpgradeStopsTheDatabaseBacksItUpAndServesOnTheNewVersion(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p, from, to := f.outOfDate()

	got := f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
	if got.Status.Reason != databases.ReasonUpgrading || f.workload(p.standby.of.Workload) != control.WorkloadStopped {
		t.Fatalf("a database told to upgrade is %+v, want it upgrading with its standby stopped", got.Status)
	}
	size := largest()
	for name, call := range map[string]func() error{
		"start":   func() error { _, err := f.databases.Start(t.Context(), f.ws, p.db.ID); return err },
		"back up": func() error { _, err := f.databases.CreateBackup(t.Context(), f.ws, p.db.ID); return err },
		"resize": func() error {
			_, err := f.databases.Update(t.Context(), f.ws, p.db.ID, databases.UpdateRequest{Size: &size})
			return err
		},
	} {
		if err := call(); apitypes.CodeOf(err) != apitypes.Conflict {
			t.Errorf("%s during the upgrade = %v, want a conflict", name, err)
		}
	}

	f.settle()
	if f.workload(p.primary.of.Workload) != control.WorkloadActive {
		t.Fatal("the upgrade went on before the old version had put its programs on the disk")
	}
	f.End(p.primary.engine)
	old := f.run(p.primary.of)
	old.asPrimary(false, false)
	f.settle()
	if f.workload(p.primary.of.Workload) != control.WorkloadStopped {
		t.Fatal("the prepared database was not stopped for its backup")
	}
	f.Passes()
	f.settle()
	if n := len(f.ec2.Snapshots()); n != 0 || f.get(p.db.ID).MajorVersion != int(from) {
		t.Fatalf("with its engine still running the database is on %d with %d backups, want %d and none", f.get(p.db.ID).MajorVersion, n, from)
	}
	f.End(old.engine)
	f.Passes()
	if n := len(f.ec2.Snapshots()); n != 1 {
		t.Fatalf("the stopped database has %d backups, want one before it is converted", n)
	}
	f.settle()
	if f.get(p.db.ID).MajorVersion != int(from) {
		t.Fatal("the disk was given to the new version while the standby still ran the old one")
	}
	f.End(p.standby.engine)
	f.settle()
	if f.get(p.db.ID).MajorVersion != int(to) || f.workload(p.primary.of.Workload) != control.WorkloadActive || f.workload(p.standby.of.Workload) != control.WorkloadStopped {
		t.Fatalf("backed up, the database is on %d; want its primary alone started on %d", f.get(p.db.ID).MajorVersion, to)
	}

	if f.get(p.db.ID).ClusterEpoch == got.ClusterEpoch {
		t.Fatal("the conversion got no epoch of its own, and a disk is converted once in each")
	}

	primary := f.run(p.primary.of)
	f.settle()
	if got := f.get(p.db.ID); got.Status.Reason != databases.ReasonUpgrading {
		t.Fatalf("before the new version serves the database is %+v, want it still upgrading", got.Status)
	}
	primary.asPrimary(false, false)
	f.settle()
	if got := f.get(p.db.ID); got.Status.Phase != databases.PhaseReady || got.MajorVersion != int(to) || got.UpgradeFailure != "" {
		t.Fatalf("serving the new version the database is %+v on %d after %q, want it ready", got.Status, got.MajorVersion, got.UpgradeFailure)
	}
	if f.workload(p.standby.of.Workload) != control.WorkloadActive {
		t.Fatal("the standby was not started again once the primary served the new version")
	}
}

func TestAnUpgradeThatFailsLeavesTheDatabaseStartedOnItsVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		fail func(f *fixture, p pair)
	}{
		{name: "the old version cannot be prepared", fail: func(f *fixture, p pair) {
			f.End(p.primary.engine)
			f.run(p.primary.of).givesBack()
		}},
		{name: "the old version does not start", fail: func(f *fixture, p pair) {
			f.End(p.primary.engine)
			f.crashesUntilGivenUp(p.primary.of)
		}},
		{name: "the backup fails", fail: func(f *fixture, p pair) {
			f.refuseSnapshots("IncorrectState")
			f.prepared(p.primary)
			f.Passes()
		}},
		{name: "the data cannot be converted", fail: func(f *fixture, p pair) {
			f.converting(p.primary)
			f.run(p.primary.of).givesBack()
		}},
		{name: "AWS does not take the backup", fail: func(f *fixture, p pair) {
			f.refuseSnapshots("SnapshotLimitExceeded")
			f.prepared(p.primary)
			f.Passes()
			f.settle()
			if got := f.get(p.db.ID); got.Status.Reason != databases.ReasonUpgrading {
				f.t.Fatalf("before its time is up the database is %+v, want it waiting for the backup", got.Status)
			}
			dbtest.Exec(f.t, f.pool, "update block_volume_snapshots set taken_at = now() - interval '1 day'")
		}},
		{name: "no container of the new version reaches the disk", fail: func(f *fixture, p pair) {
			f.converting(p.primary)
			unmounted := p.primary.of
			unmounted.Volume = nil
			f.run(unmounted).fails(execution.ContainerExit{Reason: execution.StopStartFailed, Message: "the machine has no such disk", Final: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p, from, to := f.outOfDate()
			f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
			preparing := f.script(p.db.Workload)
			f.End(p.standby.engine)
			tc.fail(f, p)
			f.settle()

			got := f.get(p.db.ID)
			if got.MajorVersion != int(from) || got.UpgradeFailure == "" || got.Status.Reason == databases.ReasonUpgrading {
				t.Fatalf("the database is on %d, %+v, with failure %q; want it on %d and the reason told", got.MajorVersion, got.Status, got.UpgradeFailure, from)
			}
			for _, n := range []*node{p.primary, p.standby} {
				if f.workload(n.of.Workload) != control.WorkloadActive {
					t.Errorf("the %s was left stopped", n.of.Role)
				}
			}
			if f.script(p.primary.of.Workload) != f.script(p.standby.of.Workload) || f.script(p.primary.of.Workload) == preparing {
				t.Error("the primary does not run its version's ordinary command")
			}
		})
	}
}

func TestADatabaseThatDoesNotStartOnItsNewVersionWaitsForItsOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		then     func(f *fixture, n *node)
		ready    bool
		noBackup bool
	}{
		{name: "and serves once it starts", ready: true, then: func(_ *fixture, n *node) { n.asPrimary(false, false) }},
		{name: "and goes back once it gives the data back", then: func(_ *fixture, n *node) { n.givesBack() }},
		{name: "and is offered no backup that failed", noBackup: true, then: func(_ *fixture, n *node) { n.givesBack() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p, from, to := f.outOfDate()
			f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
			f.End(p.standby.engine)
			f.converting(p.primary)
			if tc.noBackup {
				dbtest.Exec(t, f.pool, "update block_volume_snapshots set state = 'failed'")
			}
			f.crashesUntilGivenUp(p.primary.of)
			f.settle()
			if got := f.get(p.db.ID); got.MajorVersion != int(to) || strings.Contains(got.UpgradeFailure, "backup") == tc.noBackup || got.Status.Phase != databases.PhaseStopped {
				t.Fatalf("the database is on %d, %+v, with failure %q; want it stopped on %d and only a backup it has named", got.MajorVersion, got.Status, got.UpgradeFailure, to)
			}
			size := largest()
			f.update(p.db.ID, databases.UpdateRequest{Size: &size})
			if _, err := f.databases.Start(t.Context(), f.ws, p.db.ID); err != nil {
				t.Fatal(err)
			}
			if got := f.releasedSpec(p.db.Workload).Pod.Database.Size; got != size {
				t.Fatalf("resized, the database starts at %s, want %s", got, size)
			}
			if f.workload(p.standby.of.Workload) != control.WorkloadStopped {
				t.Fatal("the standby was started before its primary serves")
			}
			f.run(p.primary.of).crashes()
			f.settle()
			if got := f.get(p.db.ID); got.Status.Reason != databases.ReasonUpgrading {
				t.Fatalf("started again, one failed start left the database %+v, want it tried as often as before", got.Status)
			}
			tc.then(f, f.run(p.primary.of))
			f.settle()
			got, want := f.get(p.db.ID), from
			if tc.ready {
				want = to
			}
			if got.MajorVersion != int(want) || (got.UpgradeFailure == "") != tc.ready || f.workload(p.standby.of.Workload) != control.WorkloadActive {
				t.Fatalf("the database is on %d with failure %q, want it on %d with its standby started", got.MajorVersion, got.UpgradeFailure, want)
			}
		})
	}
}

func TestADatabaseDeletedBeforeItsUpgradeEndedLeavesTheBackupFromBeforeToo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		last func(f *fixture, n *node) *node
	}{
		{name: "while its data is converted", last: func(f *fixture, n *node) *node { return f.run(n.of) }},
		{name: "once the new version failed to start", last: func(f *fixture, n *node) *node {
			n = f.crashesUntilGivenUp(n.of)
			f.settle()
			return n
		}},
		{name: "as the new version took its first writes", last: func(f *fixture, n *node) *node {
			n = f.run(n.of)
			n.asPrimary(false, false)
			return n
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db, n, from, to := f.behind(apitypes.Postgres)
			f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
			f.converting(n)
			last := tc.last(f, n)
			deleted, err := f.databases.Delete(t.Context(), f.ws, db.ID, true)
			if err != nil || deleted.FinalBackup == nil || deleted.KeptBackup == nil {
				t.Fatalf("the delete names %+v, %v; want both backups it keeps", deleted, err)
			}
			f.End(last.engine)
			f.Passes()
			kept := map[int32]bool{}
			for _, b := range f.backups() {
				kept[b.MajorVersion] = b.State == storage.BlockVolumeSnapshotReady && b.ExpiresAt == nil
			}
			if want := map[int32]bool{from: true, to: true}; !maps.Equal(kept, want) || len(f.ec2.Volumes()) != 0 {
				t.Fatalf("backups %+v and volumes %+v, want the one from before and one of the disk, both kept until deleted", f.backups(), f.ec2.Volumes())
			}
		})
	}
}

func TestStoppingADatabaseEndsItsUpgradeOnTheVersionItsDataIsOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		runUntil              func(f *fixture, n *node) (running *node)
		diskTaken, unfinished bool
	}{
		{name: "while it waits for a machine for the old version", runUntil: func(f *fixture, n *node) *node {
			f.End(n.engine)
			return nil
		}},
		{name: "while it waits for its backup", runUntil: func(f *fixture, n *node) *node {
			f.refuseSnapshots("SnapshotLimitExceeded")
			f.prepared(n)
			return nil
		}},
		{name: "while it waits for a machine for the new version", runUntil: func(f *fixture, n *node) *node {
			f.converting(n)
			return nil
		}},
		{name: "as its data is converted", diskTaken: true, unfinished: true, runUntil: func(f *fixture, n *node) *node {
			f.converting(n)
			return f.run(n.of)
		}},
		{name: "as the new version begins to serve", diskTaken: true, runUntil: func(f *fixture, n *node) *node {
			f.converting(n)
			n = f.run(n.of)
			n.asPrimary(false, false)
			return n
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p, want, to := f.outOfDate()
			f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
			f.End(p.standby.engine)
			running := tc.runUntil(f, p.primary)
			if _, err := f.databases.Stop(t.Context(), f.ws, p.db.ID); err != nil {
				t.Fatal(err)
			}
			f.settle()
			if running != nil {
				f.End(running.engine)
			}
			if tc.diskTaken {
				want = to
			}
			f.settle()
			f.Passes()
			got := f.get(p.db.ID)
			if got.Status.Phase != databases.PhaseStopped || got.MajorVersion != int(want) || (got.UpgradeFailure != "") != tc.unfinished {
				t.Fatalf("the database is %+v on %d with failure %q, want it stopped on %d", got.Status, got.MajorVersion, got.UpgradeFailure, want)
			}
			for _, b := range f.backups() {
				if b.State == storage.BlockVolumeSnapshotCreating {
					t.Error("the ended upgrade still waits for a backup, which keeps later ones from being taken")
				}
			}
			if _, err := f.databases.Start(t.Context(), f.ws, p.db.ID); err != nil {
				t.Fatal(err)
			}
			if again := f.get(p.db.ID).ClusterEpoch; tc.unfinished && again <= got.ClusterEpoch {
				t.Fatalf("started again in epoch %d, in which the disk was already converted once and is not again", again)
			}
			f.run(p.primary.of).asPrimary(false, false)
			f.settle()
			if got := f.get(p.db.ID); got.Status.Phase != databases.PhaseReady || got.MajorVersion != int(want) {
				t.Fatalf("started again, the database is %+v on %d", got.Status, got.MajorVersion)
			}
		})
	}
}

func TestStoppingAnUpgradeAsAWSTakesItsBackupLeavesNoneBehind(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, n, _, to := f.behind(apitypes.Postgres)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
		switch {
		case call.Action == "CreateSnapshot":
			if _, err := f.databases.Stop(t.Context(), f.ws, db.ID); err != nil {
				t.Error(err)
			}
		case call.Action == "DescribeSnapshots" && strings.Contains(call.Form.Encode(), "tag%3A"):
			// EC2 lists a new snapshot's tags late.
			return ec2fake.OK(`<DescribeSnapshotsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><snapshotSet/></DescribeSnapshotsResponse>`), true
		}
		return ec2fake.Reply{}, false
	}
	f.prepared(n)
	f.Passes()
	f.Passes()
	if left := f.ec2.Snapshots(); len(left) != 0 || len(f.backups()) != 0 {
		t.Fatalf("EC2 holds %+v and the workspace %+v, want neither", left, f.backups())
	}
}

func TestAnUpgradeEndsOnlyOnceTheNewVersionHasLoadedItsData(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, n, _, to := f.behind(apitypes.Valkey)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.End(n.engine)
	f.Passes()
	f.settle()
	loading := &node{f: f, id: n.id, of: n.of, engine: f.Place(db)}
	loading.asPrimary(false, false)
	f.settle()
	if got := f.get(db.ID); got.Status.Reason != databases.ReasonUpgrading {
		t.Fatalf("while the new version loads its data the database is %+v, want it upgrading", got.Status)
	}
	f.Serve(loading.engine)
	f.settle()
	if got := f.get(db.ID); got.Status.Phase != databases.PhaseReady {
		t.Fatalf("once it is loaded the database is %+v", got.Status)
	}
}

func TestABackupAskedForBeforeAnUpgradeIsNeverTakenOfTheConvertedDisk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		failedOver bool
	}{
		{name: "of the disk that is converted"},
		{name: "of the standby's disk, which copies the converted one", failedOver: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p, from, to := f.outOfDate()
			before, err := f.databases.CreateBackup(t.Context(), f.ws, p.db.ID)
			if err != nil {
				t.Fatal(err)
			}
			f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
				return ec2fake.Error(http.StatusBadRequest, "SnapshotLimitExceeded", "refused"),
					call.Action == "CreateSnapshot" && strings.Contains(call.Form.Encode(), before.ID.String())
			}
			primary, stopped := p.primary, p.standby
			if tc.failedOver {
				primary, stopped = stopped, primary
			}
			f.End(stopped.engine)
			f.settle()
			primary.asPrimary(false, false)
			f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
			f.converting(primary)
			f.ec2.Refuse = nil
			f.run(primary.of).asPrimary(false, false)
			f.settle()
			f.Passes()
			if got := f.get(p.db.ID); got.MajorVersion != int(to) || got.Primary != primary.id || got.Status.Phase != databases.PhaseReady {
				t.Fatalf("the database is %+v on %d, want it ready on %d", got.Status, got.MajorVersion, to)
			}
			if kept := f.backups(); len(kept) != 1 || kept[0].ID == before.ID || kept[0].MajorVersion != from || len(f.ec2.Snapshots()) != 1 {
				t.Fatalf("backups %+v, want only the one taken before the disk was converted", kept)
			}
		})
	}
}

func TestASchedulerWithoutTheNewVersionLeavesTheUpgradeAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, n, _, to := f.behind(apitypes.Postgres)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.prepared(n)
	f.Passes()
	config := databases.DefaultConfig()
	config.Images = databases.WithoutNewestImages()
	behind := databases.NewDatabases(f.pool, f.storage, f.compute, f.execution, f.secrets, config)
	settleBehind := func() {
		t.Helper()
		if _, err := behind.SettleClusters(t.Context(), f.logger); err != nil {
			t.Fatal(err)
		}
	}
	settleBehind()
	f.settle()
	f.run(n.of).asPrimary(false, false)
	settleBehind()
	if got := f.get(db.ID); got.Status.Reason != databases.ReasonUpgrading || f.workload(db.Workload) != control.WorkloadActive {
		t.Fatalf("a scheduler without the version left the database %+v", got.Status)
	}
	f.settle()
	if got := f.get(db.ID); got.Status.Phase != databases.PhaseReady || got.MajorVersion != int(to) {
		t.Fatalf("the database is %+v on %d, want it ready on %d", got.Status, got.MajorVersion, to)
	}
}

func TestAnUpgradeAskedForAsTheStandbyIsPlacedKeepsTheStandbyStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.create(apitypes.Postgres, true)
	f.run(f.nodes(db.ID)[0]).asPrimary(false, false)
	from, to := f.older(db)
	err := dbtest.DecideDuring(t, f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `update databases set upgrade_from = $2, upgrade_to = $3, upgrade_step = 'prepare', upgrade_step_at = now() where id = $1`,
			uuid.UUID(db.ID), from, to)
		return err
	}, func() error {
		_, err := f.databases.SettleClusters(t.Context(), f.logger)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.workload(f.nodes(db.ID)[1].Workload) != control.WorkloadStopped {
		t.Fatal("the standby was started in the middle of the upgrade")
	}
}

func TestACacheServesTheNewVersionOnlyOnceTheOldContainerEnded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, err := f.databases.Create(t.Context(), f.ws, databases.CreateRequest{Name: "orders", Engine: apitypes.Valkey, Size: smallest(), Mode: databases.ModeCache})
	if err != nil {
		t.Fatal(err)
	}
	old := f.run(f.nodes(db.ID)[0])
	old.asPrimary(false, false)
	from, to := f.older(db)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.settle()
	old.asPrimary(false, false)
	f.settle()
	if got := f.get(db.ID); got.MajorVersion != int(from) || got.Status.Reason != databases.ReasonUpgrading {
		t.Fatalf("with the old container running the cache is on %d, %+v", got.MajorVersion, got.Status)
	}
	f.End(old.engine)
	f.settle()
	f.run(old.of).asPrimary(false, false)
	f.settle()
	if got := f.get(db.ID); got.MajorVersion != int(to) || got.Status.Phase != databases.PhaseReady {
		t.Fatalf("the cache is on %d, %+v; want it ready on %d", got.MajorVersion, got.Status, to)
	}
}

func TestAnUpgradeIsRefusedWhenItCouldNotKeepTheDatabaseWorking(t *testing.T) {
	t.Parallel()
	size := largest()
	for _, tc := range []struct {
		name                          string
		behindNewest, askedPastNewest int32
		also                          *string
		cold                          bool
		want                          apitypes.ErrorCode
	}{
		{name: "to an older version", askedPastNewest: -1, want: apitypes.InvalidRequest},
		{name: "to a version the platform does not run", askedPastNewest: 1, want: apitypes.InvalidRequest},
		{name: "from a version whose programs the platform no longer has", behindNewest: 2, want: apitypes.Unsupported},
		{name: "with another change", behindNewest: 1, also: &size, want: apitypes.InvalidRequest},
		{name: "before the database serves", behindNewest: 1, cold: true, want: apitypes.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			if !tc.cold {
				f.run(f.nodes(db.ID)[0]).asPrimary(false, false)
			}
			from, to := int32(db.MajorVersion)-tc.behindNewest, int32(db.MajorVersion)+tc.askedPastNewest
			dbtest.Exec(t, f.pool, "update databases set major_version = $2 where id = $1", uuid.UUID(db.ID), from)
			if _, err := f.databases.Update(t.Context(), f.ws, db.ID, databases.UpdateRequest{MajorVersion: &to, Size: tc.also}); apitypes.CodeOf(err) != tc.want {
				t.Fatalf("upgrade = %v, want %s", err, tc.want)
			}
			if got := f.get(db.ID); f.workload(db.Workload) != control.WorkloadActive || got.MajorVersion != int(from) || got.Status.Reason == databases.ReasonUpgrading {
				t.Fatal("the refused upgrade changed the database")
			}
		})
	}
}

func TestAStoppedDatabaseIsUpgradedAndStarted(t *testing.T) {
	t.Parallel()
	for _, engine := range []apitypes.DatabaseEngine{apitypes.Postgres, apitypes.Valkey} {
		t.Run(string(engine), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.create(engine, false)
			n := f.run(f.nodes(db.ID)[0])
			if _, err := f.databases.Stop(t.Context(), f.ws, db.ID); err != nil {
				t.Fatal(err)
			}
			f.End(n.engine)
			_, to := f.older(db)
			f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
			if engine == apitypes.Postgres {
				old := f.run(n.of)
				old.asPrimary(false, false)
				f.settle()
				f.End(old.engine)
			}
			f.Passes()
			f.settle()
			f.run(n.of).asPrimary(false, false)
			f.settle()
			if got := f.get(db.ID); got.Status.Phase != databases.PhaseReady || got.MajorVersion != int(to) {
				t.Fatalf("the database is %+v on %d, want it ready on %d", got.Status, got.MajorVersion, to)
			}
			if backups := f.backups(); len(backups) != 1 || backups[0].Kind != storage.BlockVolumeSnapshotUpgrade || backups[0].State != storage.BlockVolumeSnapshotReady {
				t.Fatalf("backups %+v, want the one taken before the upgrade", backups)
			}
		})
	}
}

func TestTheLogsSayWhyAnUpgradeWentBack(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, n, _, to := f.behind(apitypes.Postgres)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.converting(n)
	converting := f.run(n.of)
	const why = "the extension postgis is not available"
	err := f.execution.AppendContainerLogs(t.Context(), converting.engine.Host, execution.ContainerID(converting.engine.Container),
		[]execution.ContainerLogLine{{LogLine: execution.LogLine{Stream: execution.LogStderr, Data: why, Time: time.Now()}}})
	if err != nil {
		t.Fatal(err)
	}
	converting.givesBack()
	f.settle()
	f.run(n.of).asPrimary(false, false)
	source, err := f.databases.LogSource(t.Context(), f.ws, db.ID)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	err = f.databases.StreamLogs(t.Context(), dbtest.NewListener(t, f.pool, database.ChannelLogs), source, execution.LogQuery{Tail: 10},
		func(entries []execution.ContainerLogEntry) error {
			for _, e := range entries {
				lines = append(lines, e.Data)
			}
			return nil
		})
	if err != nil || !slices.Contains(lines, why) {
		t.Fatalf("the database's logs are %q, %v; want %q among them", lines, err, why)
	}
}

func TestTheBackupFromBeforeAnUnfinishedUpgradeIsNotReplaced(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, n, from, to := f.behind(apitypes.Postgres)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.converting(n)
	running := f.run(n.of)
	if _, err := f.databases.Stop(t.Context(), f.ws, db.ID); err != nil {
		t.Fatal(err)
	}
	f.End(running.engine)
	f.settle()
	for range f.keptBackups() + 1 {
		f.backUp(db)
		f.takeBackups()
		f.Passes()
	}
	if kept := f.backups(); !slices.ContainsFunc(kept, func(b databases.Backup) bool { return b.MajorVersion == from && b.ExpiresAt == nil }) {
		t.Fatalf("backups %+v, want the one of version %d kept: the disk may not go back to it", kept, from)
	}
}

func TestARestoredDatabaseConvertsItsDiskInAnEpochTheDiskHasNotSeen(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db, n, _, to := f.behind(apitypes.Postgres)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.converting(n)
	f.crashesUntilGivenUp(n.of)
	f.settle()
	tried := f.get(db.ID).ClusterEpoch
	restored, err := f.databases.Restore(t.Context(), f.ws, databases.RestoreRequest{Backup: f.backUp(db).ID, Name: "orders-copy", Size: smallest()})
	if err != nil {
		t.Fatal(err)
	}
	if restored.ClusterEpoch <= tried {
		t.Fatalf("the restored database begins at epoch %d, want one after %d, in which its disk was tried", restored.ClusterEpoch, tried)
	}
}

func TestAStartGivesTheDiskAnotherConversion(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	f.crashesUntilGivenUp(f.nodes(db.ID)[0])
	before := f.get(db.ID).ClusterEpoch
	if _, err := f.databases.Start(t.Context(), f.ws, db.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.get(db.ID).ClusterEpoch; got <= before {
		t.Fatalf("started again in epoch %d after %d; a disk restored from before a conversion is converted once in each", got, before)
	}
}
