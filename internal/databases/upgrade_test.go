package databases_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// older makes the database one of the version before its engine's newest.
func (f *fixture) older(db databases.Database) (from, to int32) {
	f.t.Helper()
	to = int32(db.MajorVersion)
	dbtest.Exec(f.t, f.pool, "update databases set major_version = $2 where coalesce(replica_of, id) = $1", uuid.UUID(db.ID), to-1)
	return to - 1, to
}

func (n *node) fails(reason string, exit int) {
	n.f.t.Helper()
	n.f.Release(n.engine)
	dbtest.Exec(n.f.t, n.f.pool, "update containers set stop_reason = $2, exit_code = $3 where id = $1", n.engine.Container, reason, exit)
}

// prepared runs the upgrade to where its backup is asked for and no
// container holds the disk.
func (f *fixture) prepared(n *node) {
	f.t.Helper()
	f.End(n.engine)
	old := f.run(n.of)
	old.asPrimary(false, false)
	f.settle()
	f.End(old.engine)
}

// converting runs the upgrade to where the new version is started on the
// backed up disk.
func (f *fixture) converting(n *node) {
	f.t.Helper()
	f.prepared(n)
	f.Passes()
	f.settle()
}

func (f *fixture) script(id control.WorkloadID) string {
	f.t.Helper()
	return strings.Join(*f.releasedSpec(id).Pod.Command, " ")
}

func TestAnUpgradeStopsTheDatabaseBacksItUpAndServesOnTheNewVersion(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	from, to := f.older(p.db)

	got := f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
	if got.Status.Reason != databases.ReasonUpgrading || f.workload(p.standby.of.Workload) != control.WorkloadStopped {
		t.Fatalf("a database told to upgrade is %+v, want it upgrading with its standby stopped", got.Status)
	}
	size := largest()
	for name, call := range map[string]func() error{
		"start":   func() error { _, err := f.databases.Start(t.Context(), f.ws, p.db.ID); return err },
		"stop":    func() error { _, err := f.databases.Stop(t.Context(), f.ws, p.db.ID); return err },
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

	f.End(p.standby.engine)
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
	if f.get(p.db.ID).MajorVersion != int(to) || f.workload(p.primary.of.Workload) != control.WorkloadActive || f.workload(p.standby.of.Workload) != control.WorkloadStopped {
		t.Fatalf("backed up, the database is on %d; want its primary alone started on %d", f.get(p.db.ID).MajorVersion, to)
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
			f.run(p.primary.of).fails("start_failed", databases.UnconvertedExit)
		}},
		{name: "the old version does not start", fail: func(f *fixture, p pair) {
			f.End(p.primary.engine)
			for range execution.StartFailureLimit {
				f.run(p.primary.of).fails("crashed", 1)
			}
		}},
		{name: "the backup fails", fail: func(f *fixture, p pair) {
			f.refuseSnapshots()
			f.prepared(p.primary)
			f.Passes()
		}},
		{name: "the data cannot be converted", fail: func(f *fixture, p pair) {
			f.converting(p.primary)
			f.run(p.primary.of).fails("start_failed", databases.UnconvertedExit)
		}},
		{name: "AWS does not take the backup", fail: func(f *fixture, p pair) {
			f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
				return ec2fake.Error(http.StatusBadRequest, "SnapshotLimitExceeded", "refused"), call.Action == "CreateSnapshot"
			}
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
			for range execution.StartFailureLimit {
				f.run(unmounted).fails("start_failed", 0)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p := f.streaming(apitypes.Postgres)
			from, to := f.older(p.db)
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
		name  string
		then  func(f *fixture, n *node)
		ready bool
	}{
		{name: "and serves once it starts", ready: true, then: func(_ *fixture, n *node) { n.asPrimary(false, false) }},
		{name: "and goes back once it gives the data back", then: func(_ *fixture, n *node) { n.fails("exited", databases.UnconvertedExit) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p := f.streaming(apitypes.Postgres)
			from, to := f.older(p.db)
			f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
			f.End(p.standby.engine)
			f.converting(p.primary)
			for range execution.StartFailureLimit {
				f.run(p.primary.of).fails("crashed", 1)
			}
			f.settle()
			if got := f.get(p.db.ID); got.MajorVersion != int(to) || got.UpgradeFailure == "" || got.Status.Reason == databases.ReasonUpgrading {
				t.Fatalf("the database is on %d, %+v, with failure %q; want it failed on %d", got.MajorVersion, got.Status, got.UpgradeFailure, to)
			}
			if _, err := f.databases.Stop(t.Context(), f.ws, p.db.ID); err != nil {
				t.Fatal(err)
			}
			if got := f.get(p.db.ID); got.Status.Phase != databases.PhaseStopped {
				t.Fatalf("stopped, the database is %+v", got.Status)
			}
			if _, err := f.databases.Start(t.Context(), f.ws, p.db.ID); err != nil {
				t.Fatal(err)
			}
			if f.workload(p.standby.of.Workload) != control.WorkloadStopped {
				t.Fatal("the standby was started before its primary serves")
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

func TestADatabaseDeletedBeforeItsNewVersionServesLeavesTheBackupFromBefore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// stuck is whether the new version failed every start, and retaken
		// whether EC2 lost the backup, so the disk as it is now is kept.
		stuck, retaken bool
	}{
		{name: "while it is converted"},
		{name: "once it gave up", stuck: true},
		{name: "and EC2 fails that backup", retaken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			n := f.run(f.nodes(db.ID)[0])
			n.asPrimary(false, false)
			want, to := f.older(db)
			f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
			f.converting(n)
			if tc.stuck {
				for range execution.StartFailureLimit {
					f.run(n.of).fails("crashed", 1)
				}
				f.settle()
			}
			last := f.run(n.of)
			if _, err := f.databases.Delete(t.Context(), f.ws, db.ID, true); err != nil {
				t.Fatal(err)
			}
			if tc.retaken {
				want = to
				dbtest.Exec(t, f.pool, "update block_volume_snapshots set state = 'failed'")
			}
			f.End(last.engine)
			f.Passes()
			if kept := f.backups(); len(kept) != 1 || kept[0].MajorVersion != want || kept[0].Kind != storage.BlockVolumeSnapshotFinal ||
				kept[0].State != storage.BlockVolumeSnapshotReady || kept[0].ExpiresAt != nil || len(f.ec2.Volumes()) != 0 {
				t.Fatalf("backups %+v and volumes %+v, want only one on %d, kept until deleted", kept, f.ec2.Volumes(), want)
			}
		})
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
		name string
		// runs is how many versions before the engine's newest the database
		// is, and to how many past it the one it is told to move to.
		runs, to int32
		also     *string
		cold     bool
		want     apitypes.ErrorCode
	}{
		{name: "to an older version", to: -1, want: apitypes.InvalidRequest},
		{name: "to a version the platform does not run", to: 1, want: apitypes.InvalidRequest},
		{name: "from a version whose programs the platform no longer has", runs: 2, want: apitypes.Unsupported},
		{name: "with another change", runs: 1, also: &size, want: apitypes.InvalidRequest},
		{name: "before the database serves", runs: 1, cold: true, want: apitypes.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			if !tc.cold {
				f.run(f.nodes(db.ID)[0]).asPrimary(false, false)
			}
			from, to := int32(db.MajorVersion)-tc.runs, int32(db.MajorVersion)+tc.to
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

func TestAnUpgradeThatWaitsForPaymentSaysSo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	n := f.run(f.nodes(db.ID)[0])
	n.asPrimary(false, false)
	_, to := f.older(db)
	f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
	f.End(n.engine)
	f.cannotPay()
	if got := f.get(db.ID); got.Status.Reason != databases.ReasonPaymentRequired {
		t.Fatalf("the database is %+v, want it to say a payment is missing", got.Status)
	}
}
