package databases_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

const unconvertedExit = 76

// older makes the database one the version before its engine's made.
func (f *fixture) older(db databases.Database) (from, to int32) {
	f.t.Helper()
	to = int32(db.MajorVersion)
	dbtest.Exec(f.t, f.pool, "update databases set major_version = $2 where coalesce(replica_of, id) = $1", uuid.UUID(db.ID), to-1)
	return to - 1, to
}

func (f *fixture) version(id databases.ID) int32 {
	f.t.Helper()
	return dbtest.One[int32](f.t, f.pool, "select major_version from databases where id = $1", uuid.UUID(id))
}

func (f *fixture) node(of *node) *node {
	f.t.Helper()
	for _, n := range f.nodes(of.id) {
		if n.ID == of.id {
			return f.run(n)
		}
	}
	return f.run(of.of)
}

func TestAnUpgradeStopsTheDatabaseBacksItUpAndServesOnTheNewVersion(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	from, to := f.older(p.db)

	got := f.update(p.db.ID, databases.UpdateRequest{MajorVersion: &to})
	if got.Status.Reason != databases.ReasonUpgrading || f.workload(p.primary.of.Workload) != control.WorkloadStopped || f.workload(p.standby.of.Workload) != control.WorkloadStopped {
		t.Fatalf("a database told to upgrade is %+v, want both nodes stopped for it", got.Status)
	}
	size := largest()
	for name, call := range map[string]func() error{
		"start": func() error { _, err := f.databases.Start(t.Context(), f.ws, p.db.ID); return err },
		"stop":  func() error { _, err := f.databases.Stop(t.Context(), f.ws, p.db.ID); return err },
		"resize": func() error {
			_, err := f.databases.Update(t.Context(), f.ws, p.db.ID, databases.UpdateRequest{Size: &size})
			return err
		},
	} {
		if err := call(); apitypes.CodeOf(err) != apitypes.Conflict {
			t.Errorf("%s during the upgrade = %v, want a conflict", name, err)
		}
	}

	f.Passes()
	f.settle()
	if n := len(f.ec2.Snapshots()); n != 0 || f.version(p.db.ID) != from {
		t.Fatalf("with its engine still running the database is on %d with %d backups, want %d and none", f.version(p.db.ID), n, from)
	}
	f.End(p.standby.engine)
	f.End(p.primary.engine)
	f.Passes()
	if n := len(f.ec2.Snapshots()); n != 1 {
		t.Fatalf("the stopped database has %d backups, want one before it is converted", n)
	}
	f.settle()
	if f.version(p.db.ID) != to || f.workload(p.primary.of.Workload) != control.WorkloadActive || f.workload(p.standby.of.Workload) != control.WorkloadStopped {
		t.Fatalf("backed up, the database is on %d; want its primary alone started on %d", f.version(p.db.ID), to)
	}

	primary := f.node(p.primary)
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

func TestAnUpgradeThatCannotHappenLeavesTheDatabaseOnItsVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		arrange func(f *fixture)
		fail    func(f *fixture, n *node)
	}{
		{name: "the backup fails", arrange: (*fixture).refuseSnapshots},
		{name: "the data cannot be converted", fail: func(f *fixture, n *node) {
			dbtest.Exec(f.t, f.pool, "update containers set exit_code = $2 where id = $1", n.engine.Container, unconvertedExit)
			f.Release(n.engine)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			n := f.run(f.nodes(db.ID)[0])
			n.asPrimary(false, false)
			from, to := f.older(db)
			f.update(db.ID, databases.UpdateRequest{MajorVersion: &to})
			if tc.arrange != nil {
				tc.arrange(f)
			}
			f.End(n.engine)
			f.Passes()
			f.settle()
			if tc.fail != nil {
				tc.fail(f, f.node(n))
				f.settle()
			}
			got := f.get(db.ID)
			if got.MajorVersion != int(from) || got.UpgradeFailure == "" || got.Status.Reason == databases.ReasonUpgrading {
				t.Fatalf("the database is on %d, %+v, with failure %q; want it on %d and the reason told", got.MajorVersion, got.Status, got.UpgradeFailure, from)
			}
		})
	}
}

func TestAnUpgradeIsRefusedWhenItCouldNotKeepTheDatabaseWorking(t *testing.T) {
	t.Parallel()
	size := largest()
	for _, tc := range []struct {
		name string
		to   func(from, to int32) int32
		also *string
		warm bool
		// runs is how many versions past the older one the database already is.
		runs int32
		want apitypes.ErrorCode
	}{
		{name: "to an older version", warm: true, runs: 2, to: func(_, to int32) int32 { return to }, want: apitypes.InvalidRequest},
		{name: "to a version the platform does not run", warm: true, to: func(_, to int32) int32 { return to + 1 }, want: apitypes.InvalidRequest},
		{name: "with another change", warm: true, to: func(_, to int32) int32 { return to }, also: &size, want: apitypes.InvalidRequest},
		{name: "before the database serves", to: func(_, to int32) int32 { return to }, want: apitypes.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			if tc.warm {
				f.run(f.nodes(db.ID)[0]).asPrimary(false, false)
			}
			from, to := f.older(db)
			from += tc.runs
			dbtest.Exec(t, f.pool, "update databases set major_version = $2 where id = $1", uuid.UUID(db.ID), from)
			to = tc.to(from, to)
			if _, err := f.databases.Update(t.Context(), f.ws, db.ID, databases.UpdateRequest{MajorVersion: &to, Size: tc.also}); apitypes.CodeOf(err) != tc.want {
				t.Fatalf("upgrade = %v, want %s", err, tc.want)
			}
			if f.workload(db.Workload) != control.WorkloadActive || f.version(db.ID) != from {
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
			f.Passes()
			f.settle()
			f.node(n).asPrimary(false, false)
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
