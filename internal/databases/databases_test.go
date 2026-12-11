package databases_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/databases/databasestest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type holdings struct {
	Databases, Volumes, Secrets, Workloads int
}

func (f *fixture) holdings() holdings {
	f.t.Helper()
	ws := uuid.UUID(f.ws)
	return holdings{
		Databases: f.count("databases", "workspace_id = $1 and deleted_at is null", ws),
		Volumes:   f.count("block_volumes", "workspace_id = $1 and delete_requested_at is null", ws),
		Secrets:   f.count("secrets", "workspace_id = $1", ws),
		Workloads: f.count("workloads w join apps a on a.id = w.app_id", "a.workspace_id = $1 and w.desired_state <> 'deleted'", ws),
	}
}

func (f *fixture) releasedSpec(db databases.Database) apitypes.WorkloadSpec {
	f.t.Helper()
	raw := dbtest.One[[]byte](f.t, f.pool, `
select r.spec from workloads w join releases r on r.id = w.active_release_id where w.id = $1`, uuid.UUID(db.Workload))
	var spec apitypes.WorkloadSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		f.t.Fatal(err)
	}
	return spec
}

func (f *fixture) backUp(db databases.Database) databases.Backup {
	f.t.Helper()
	backup, err := f.databases.CreateBackup(f.t.Context(), f.ws, db.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.Passes()
	return f.backup(backup.ID)
}

func (f *fixture) keptBackups() int {
	f.t.Helper()
	keep, err := billing.DatabaseBackups(f.t.Context(), f.pool, uuid.UUID(f.ws))
	if err != nil {
		f.t.Fatal(err)
	}
	return keep
}

func (f *fixture) backup(id uuid.UUID) databases.Backup {
	f.t.Helper()
	backup, err := f.storage.GetBlockVolumeSnapshot(f.t.Context(), f.ws, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return backup
}

func (f *fixture) backups() []databases.Backup {
	f.t.Helper()
	page, err := f.databases.ListBackups(f.t.Context(), f.ws, nil, "", 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return page.Snapshots
}

func TestCreateDeploysTheEngineWithItsSecretsAndVolume(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		engine apitypes.DatabaseEngine
		mode   databases.Mode
		gib    int32
		signIn string
	}{
		{name: "postgres", engine: apitypes.Postgres, mode: databases.ModeDurable, gib: 20, signIn: "postgresql://postgres:"},
		{name: "durable valkey", engine: apitypes.Valkey, mode: databases.ModeDurable, gib: 20, signIn: "redis://default:"},
		{name: "valkey cache", engine: apitypes.Valkey, mode: databases.ModeCache, signIn: "redis://default:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db, err := f.databases.Create(t.Context(), f.ws, databases.CreateRequest{
				Name: "orders", Engine: tc.engine, Size: smallest(), Mode: tc.mode, VolumeGiB: pick.NilIfZero(tc.gib),
			})
			if err != nil {
				t.Fatal(err)
			}
			durable := tc.mode == databases.ModeDurable
			if db.Engine != tc.engine || db.Mode != tc.mode || db.Size != smallest() || db.Status.Phase != databases.PhaseCreating ||
				(db.Volume != nil) != durable || (durable && db.Volume.TargetGiB != int(tc.gib)) {
				t.Fatalf("created %+v with volume %+v, want a %s %s database being created", db, db.Volume, tc.mode, tc.engine)
			}
			spec := f.releasedSpec(db)
			if f.workloadState(db) != control.WorkloadActive || spec.Pod == nil || spec.Pod.Database == nil ||
				*spec.Pod.Database != (apitypes.PodDatabase{Engine: tc.engine, Size: smallest(), Durable: durable}) {
				t.Fatalf("the active release's pod = %+v on a %s workload, want the database's engine, size and durability", spec.Pod, f.workloadState(db))
			}
			if got := pick.Value(spec.Secrets); len(got) != 0 {
				t.Fatalf("the release reads secrets %v, want none: the engine's passwords come with its node's directive", got)
			}
			names := databases.SecretsOf("orders", databases.DefaultCredential)
			password, url := *names.Password, names.URL
			values, err := f.secrets.Resolve(t.Context(), f.ws, []string{password, url})
			if err != nil {
				t.Fatal(err)
			}
			if values[password] == "" || !strings.HasPrefix(values[url], tc.signIn+values[password]+"@orders.") {
				t.Fatalf("the URL secret does not sign in to orders as %s with the password secret", tc.signIn)
			}
			if got := f.holdings(); got.Volumes != map[bool]int{true: 1}[durable] {
				t.Fatalf("the workspace holds %+v, want a volume only for a durable database", got)
			}
		})
	}
}

func TestARefusedCreateLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		options []option
		before  func(f *fixture)
		request func(*databases.CreateRequest)
		want    apitypes.ErrorCode
	}{
		{name: "the name is taken", before: func(f *fixture) { f.postgres() }, want: apitypes.Conflict},
		{name: "the workspace has its own app named db", before: func(f *fixture) {
			dbtest.Exec(f.t, f.pool, `insert into apps (workspace_id, name, state) values ($1, $2, 'active')`, uuid.UUID(f.ws), control.DatabaseApp)
		}, want: apitypes.Conflict},
		{name: "the server has no cloud fleet", options: []option{withoutFleet}, want: apitypes.Unsupported},
		{name: "the owner cannot pay", before: func(f *fixture) {
			f.cannotPay()
		}, want: apitypes.PaymentRequired},
		{name: "a postgres cache", request: func(req *databases.CreateRequest) {
			req.Mode, req.VolumeGiB = databases.ModeCache, nil
		}, want: apitypes.InvalidRequest},
		{name: "the name ends as a read address does", request: func(req *databases.CreateRequest) {
			req.Name = "orders-ro"
		}, want: apitypes.InvalidRequest},
		{name: "the name ends as the secret of a public address does", request: func(req *databases.CreateRequest) {
			req.Name = "orders-public"
		}, want: apitypes.InvalidRequest},
		{name: "the name holds what parts a database's name from a credential's", request: func(req *databases.CreateRequest) {
			req.Name = "orders--reports"
		}, want: apitypes.InvalidRequest},
		{name: "a public address on a server with no TCP edge", options: []option{withoutTCPEdge}, request: func(req *databases.CreateRequest) {
			req.Public = true
		}, want: apitypes.Unsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, tc.options...)
			if tc.before != nil {
				tc.before(f)
			}
			before := f.holdings()
			req := databases.CreateRequest{Name: "orders", Engine: apitypes.Postgres, Size: smallest(), Mode: databases.ModeDurable, VolumeGiB: new(int32(20))}
			if tc.request != nil {
				tc.request(&req)
			}
			_, err := f.databases.Create(t.Context(), f.ws, req)
			if apitypes.CodeOf(err) != tc.want {
				t.Fatalf("create = %v, want it refused as %s", err, tc.want)
			}
			if after := f.holdings(); after != before {
				t.Fatalf("the refused create left %+v where there was %+v", after, before)
			}
		})
	}
}

func (f *fixture) loseVolume(db databases.Database) {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, `
update block_volumes set state = 'lost', attach_host_id = null, holder_container_id = null, holder_boot_id = null,
       released_at = null, mounted_at = null, region = coalesce(region, 'us-east-2'), zone = coalesce(zone, 'us-east-2a')
where id = (select block_volume_id from databases where id = $1)`, uuid.UUID(db.ID))
}

func TestDeleteNeverDestroysTheLastGoodBackup(t *testing.T) {
	t.Parallel()
	const final, latest, nothing = "the final backup", "the latest backup", "nothing"
	for _, tc := range []struct {
		name    string
		final   bool
		lost    bool
		refused bool
		want    string
	}{
		{name: "with a final backup", final: true, want: final},
		{name: "with no final backup asked for", want: nothing},
		{name: "with a final backup EC2 refuses at first", final: true, refused: true, want: final},
		{name: "with a final backup of a lost volume", final: true, lost: true, want: latest},
		{name: "with no final backup of a lost volume", lost: true, want: nothing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			e := f.Run(db)
			earlier := f.backUp(db)
			if tc.lost {
				f.loseVolume(db)
			}
			if tc.refused {
				f.refuseSnapshots()
			}
			deleted, err := f.databases.Delete(t.Context(), f.ws, db.ID, tc.final)
			if err != nil {
				t.Fatal(err)
			}
			if (deleted.FinalBackup != nil) != (tc.want == final) || (deleted.KeptBackup != nil) != (tc.want == latest) {
				t.Fatalf("delete = %+v, want it to name %s", deleted, tc.want)
			}
			if _, err := f.databases.Get(t.Context(), f.ws, db.ID); apitypes.CodeOf(err) != apitypes.NotFound {
				t.Fatalf("reading the deleted database = %v, want not found", err)
			}
			if got := f.holdings(); got != (holdings{}) {
				t.Fatalf("the workspace still holds %+v", got)
			}
			stillGood := func(when string) {
				t.Helper()
				if got := f.backup(earlier.ID); got.State != storage.BlockVolumeSnapshotReady || got.ExpiresAt != nil {
					t.Fatalf("%s the earlier backup is %+v, want it kept", when, got)
				}
			}
			if tc.want != nothing {
				f.Passes()
				stillGood("with the engine still running")
			}
			if tc.lost {
				f.StopContainer(e)
				f.Passes()
			} else {
				f.End(e)
			}
			if tc.refused {
				stillGood("with the final backup refused")
				f.ec2.Refuse = nil
				f.Passes()
			}
			kept := f.backups()
			switch tc.want {
			case nothing:
				if len(kept) != 0 || len(f.ec2.Snapshots()) != 0 {
					t.Fatalf("backups %+v and EC2 snapshots %+v remain, want none", kept, f.ec2.Snapshots())
				}
			case latest:
				if len(kept) != 1 || kept[0].ID != earlier.ID || *deleted.KeptBackup != earlier.ID || kept[0].ExpiresAt != nil {
					t.Fatalf("backups = %+v and delete named %v, want only the earlier backup %s, kept until deleted", kept, deleted.KeptBackup, earlier.ID)
				}
			case final:
				if len(kept) != 1 || kept[0].ID != *deleted.FinalBackup || kept[0].Kind != storage.BlockVolumeSnapshotFinal ||
					kept[0].State != storage.BlockVolumeSnapshotReady || kept[0].ExpiresAt != nil || kept[0].Database != uuid.UUID(db.ID) {
					t.Fatalf("backups = %+v, want only the ready final backup of the database, kept until deleted", kept)
				}
				if len(f.ec2.Snapshots()) != 1 || len(f.ec2.Volumes()) != 0 {
					t.Fatalf("EC2 holds snapshots %+v and volumes %+v, want the final snapshot alone", f.ec2.Snapshots(), f.ec2.Volumes())
				}
				if err := f.databases.DeleteBackup(t.Context(), f.ws, kept[0].ID); err != nil {
					t.Fatal(err)
				}
				f.Passes()
				if len(f.ec2.Snapshots()) != 0 {
					t.Fatalf("EC2 still holds %+v after the final backup was deleted", f.ec2.Snapshots())
				}
			}
		})
	}
}

func TestRestoreMakesANewDatabaseThatIsNeverFormatted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	source := f.postgres()
	if e := f.Run(source); !e.Format {
		t.Fatal("a new database's empty volume may not be formatted")
	}
	backup := f.backUp(source)

	if _, err := f.databases.Restore(t.Context(), f.ws, databases.RestoreRequest{Backup: backup.ID, Name: "orders", Size: smallest()}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("restoring over the live database's name = %v, want a conflict", err)
	}
	restored, err := f.databases.Restore(t.Context(), f.ws, databases.RestoreRequest{Backup: backup.ID, Name: "orders-copy", Size: smallest()})
	if err != nil {
		t.Fatal(err)
	}
	if restored.ID == source.ID || restored.Engine != source.Engine || restored.RestoredFrom == nil || *restored.RestoredFrom != backup.ID ||
		restored.Volume == nil || restored.Volume.TargetGiB < source.Volume.TargetGiB || restored.Status.Reason != databases.ReasonRestoring {
		t.Fatalf("restored %+v with volume %+v, want a new database of the backup's engine no smaller than its source", restored, restored.Volume)
	}
	if got := f.get(source.ID); got.Status.Phase != databases.PhaseReady {
		t.Fatalf("the source database is %+v after a restore, want it still serving", got.Status)
	}
	if e := f.Run(restored); e.Format {
		t.Fatal("a host may format the volume restored from a backup")
	}
	first, second := *databases.SecretsOf("orders", databases.DefaultCredential).Password, *databases.SecretsOf("orders-copy", databases.DefaultCredential).Password
	values, err := f.secrets.Resolve(t.Context(), f.ws, []string{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 2 || values[first] == values[second] {
		t.Fatal("the restored database shares its source's password")
	}
}

func TestUpdateResizesAndGrowsWithoutStartingAStoppedDatabase(t *testing.T) {
	t.Parallel()
	bigger, grown, shrunk := largest(), int32(40), int32(10)
	for _, tc := range []struct {
		name    string
		stopped bool
		lost    bool
		req     databases.UpdateRequest
		refused apitypes.ErrorCode
	}{
		{name: "a running database is resized", req: databases.UpdateRequest{Size: &bigger}},
		{name: "a stopped database is resized", stopped: true, req: databases.UpdateRequest{Size: &bigger}},
		{name: "the volume grows", req: databases.UpdateRequest{VolumeGiB: &grown}},
		{name: "both at once", req: databases.UpdateRequest{Size: &bigger, VolumeGiB: &grown}},
		{name: "the volume never shrinks", req: databases.UpdateRequest{VolumeGiB: &shrunk}, refused: apitypes.InvalidRequest},
		{name: "a lost volume changes nothing", lost: true, req: databases.UpdateRequest{Size: &bigger, VolumeGiB: &grown}, refused: apitypes.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			state := control.WorkloadActive
			if tc.stopped {
				state = control.WorkloadStopped
				if _, err := f.databases.Stop(t.Context(), f.ws, db.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lost {
				f.loseVolume(db)
			}
			wantSize, wantGiB := db.Size, db.Volume.TargetGiB
			if tc.refused == "" {
				if tc.req.Size != nil {
					wantSize = *tc.req.Size
				}
				if tc.req.VolumeGiB != nil {
					wantGiB = int(*tc.req.VolumeGiB)
				}
			}
			_, err := f.databases.Update(t.Context(), f.ws, db.ID, tc.req)
			if apitypes.CodeOf(err) != tc.refused && (err != nil || tc.refused != "") {
				t.Fatalf("update = %v, want code %q", err, tc.refused)
			}
			got := f.get(db.ID)
			if released := f.releasedSpec(db).Pod.Database.Size; got.Size != wantSize || released != wantSize || got.Volume.TargetGiB != wantGiB {
				t.Fatalf("after the update the database is %s with a %d GiB volume and its release is %s, want %s and %d GiB",
					got.Size, got.Volume.TargetGiB, released, wantSize, wantGiB)
			}
			if f.workloadState(db) != state {
				t.Fatalf("after the update the workload is %s, want it left %s", f.workloadState(db), state)
			}
		})
	}
}

func TestADatabaseWithoutAStandbyMovesItsVolumeToItsNextHostOnlyOnceTheOldOneCannotWrite(t *testing.T) {
	t.Parallel()
	bigger := largest()
	for _, tc := range []struct {
		name       string
		leave      func(f *fixture, e databasestest.Engine)
		moves      bool
		terminated bool
	}{
		{name: "resized onto another host", moves: true, leave: func(f *fixture, e databasestest.Engine) {
			f.Release(e)
			f.Drain(e)
		}},
		{name: "its host went silent and was terminated", moves: true, terminated: true, leave: func(f *fixture, e databasestest.Engine) {
			f.Lose(e)
			f.Terminate(e)
		}},
		{name: "its host went silent and still runs", leave: func(f *fixture, e databasestest.Engine) { f.Lose(e) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			first := f.Run(db)
			if _, err := f.databases.Update(t.Context(), f.ws, db.ID, databases.UpdateRequest{Size: &bigger}); err != nil {
				t.Fatal(err)
			}
			tc.leave(f, first)
			volume := f.ec2.Volumes()[0].ID
			next, err := f.TryPlace(db)
			attached := ""
			if a := f.ec2.Volumes()[0].Attachment; a != nil {
				attached = a.Instance
			}
			if !tc.moves {
				if err == nil || attached != first.Instance {
					t.Fatalf("the next host was granted the volume (%v) and EC2 attaches it to %q; want it left on %s", err, attached, first.Instance)
				}
				return
			}
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			running := f.ec2.Instances[first.Instance].State == "running"
			if attached != next.Instance || next.Format || len(f.ec2.Volumes()) != 1 || f.ec2.Volumes()[0].ID != volume || running == tc.terminated {
				t.Fatalf("the volume is attached to %q, may be formatted %t, EC2 holds %+v and the first instance is running %t; want the one formatted volume on %s",
					attached, next.Format, f.ec2.Volumes(), running, next.Instance)
			}
			f.Serve(next)
			if got := f.get(db.ID); got.Status.Phase != databases.PhaseReady || got.Size != bigger {
				t.Fatalf("on its next host the database is %+v at %s, want it ready at %s", got.Status, got.Size, bigger)
			}
		})
	}
}

func TestStopKeepsTheDatabaseAndStartRunsItAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	e := f.Run(db)
	if got := f.get(db.ID); got.Status.Phase != databases.PhaseReady || got.Container == nil || uuid.UUID(*got.Container) != e.Container {
		t.Fatalf("with its engine ready the database is %+v on container %v", got.Status, got.Container)
	}
	stopping, err := f.databases.Stop(t.Context(), f.ws, db.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stopping.Status.Phase != databases.PhaseStopping || f.workloadState(db) != control.WorkloadStopped {
		t.Fatalf("a stopped database whose engine still runs is %+v on a %s workload", stopping.Status, f.workloadState(db))
	}
	f.End(e)
	stopped := f.get(db.ID)
	if stopped.Status.Phase != databases.PhaseStopped || stopped.Volume == nil || len(f.ec2.Volumes()) != 1 || f.holdings().Secrets != 2 {
		t.Fatalf("a stopped database is %+v with volume %+v and EC2 volumes %+v, want it stopped with its volume and secrets kept",
			stopped.Status, stopped.Volume, f.ec2.Volumes())
	}
	starting, err := f.databases.Start(t.Context(), f.ws, db.ID)
	if err != nil {
		t.Fatal(err)
	}
	if starting.Status.Phase != databases.PhaseStarting || f.workloadState(db) != control.WorkloadActive {
		t.Fatalf("a started database is %+v on a %s workload, want it starting", starting.Status, f.workloadState(db))
	}
	if again := f.Run(db); again.Format {
		t.Fatal("a host may format the volume of a database that ran before")
	}
	if got := f.get(db.ID); got.Status.Phase != databases.PhaseReady {
		t.Fatalf("started again the database is %+v, want it ready", got.Status)
	}
}

func TestAStartThatCannotRunTheDatabaseIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		arrange func(f *fixture, db databases.Database)
		want    apitypes.ErrorCode
	}{
		{name: "the owner cannot pay", arrange: func(f *fixture, _ databases.Database) { f.cannotPay() }, want: apitypes.PaymentRequired},
		{name: "its volume is lost", arrange: func(f *fixture, db databases.Database) { f.loseVolume(db) }, want: apitypes.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			if _, err := f.databases.Stop(t.Context(), f.ws, db.ID); err != nil {
				t.Fatal(err)
			}
			tc.arrange(f, db)
			if _, err := f.databases.Start(t.Context(), f.ws, db.ID); apitypes.CodeOf(err) != tc.want {
				t.Fatalf("start = %v, want %s", err, tc.want)
			}
			if f.workloadState(db) != control.WorkloadStopped {
				t.Fatalf("the refused start left the workload %s", f.workloadState(db))
			}
		})
	}
}

func TestStartRunsADatabaseThatStoppedStartingAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	dbtest.Exec(t, f.pool, `update releases set start_failures = $2 where id = (select active_release_id from workloads where id = $1)`,
		uuid.UUID(db.Workload), execution.StartFailureLimit)
	if got := f.get(db.ID).Status; got.Phase != databases.PhaseFailed || got.Reason != databases.ReasonStartFailed {
		t.Fatalf("a database whose starts kept failing is %+v, want failed with start_failed", got)
	}
	started, err := f.databases.Start(t.Context(), f.ws, db.ID)
	if err != nil || started.Status.Phase == databases.PhaseFailed {
		t.Fatalf("started again the database is %+v, %v; want it on its way to serving", started.Status, err)
	}
}

func TestAWorkspaceLosingItsDataLosesItsDatabases(t *testing.T) {
	t.Parallel()
	unfunded := func(f *fixture) {
		if _, err := f.storage.DeleteUnfunded(f.t.Context(), f.ws); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		connected bool
		delete    func(f *fixture) (int, error)
		storage   func(f *fixture)
	}{
		{name: "the workspace is deleted",
			delete: func(f *fixture) (int, error) { return f.databases.DeleteWorkspaceDatabases(f.t.Context(), f.ws) },
			storage: func(f *fixture) {
				emptied := false
				for range databasestest.Rounds {
					var err error
					if emptied, err = f.storage.DeleteWorkspaceStorage(f.t.Context(), f.logger, f.ws); err != nil {
						f.t.Fatal(err)
					}
					// A deleted backup's row goes once a metering pass has billed it.
					if _, err := billing.NewBilling(f.pool, billing.Config{SessionPool: f.pool}, f.logger).Meter(f.t.Context()); err != nil {
						f.t.Fatal(err)
					}
					f.Pass()
				}
				if !emptied {
					f.t.Fatal("the workspace's storage is not deleted")
				}
				dbtest.Exec(f.t, f.pool, `delete from workspaces where id = $1`, uuid.UUID(f.ws))
			}},
		{name: "its owner's unfunded period ends",
			delete:  func(f *fixture) (int, error) { return f.databases.DeleteUnfundedDatabases(f.t.Context(), f.ws) },
			storage: func(f *fixture) { unfunded(f); f.Passes() }},
		{name: "its owner's unfunded period ends and it runs in a connected AWS account", connected: true,
			delete:  func(f *fixture) (int, error) { return f.databases.DeleteUnfundedDatabases(f.t.Context(), f.ws) },
			storage: unfunded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			if _, err := f.databases.Create(t.Context(), f.ws, databases.CreateRequest{
				Name: "sessions", Engine: apitypes.Valkey, Size: smallest(), Mode: databases.ModeCache,
			}); err != nil {
				t.Fatal(err)
			}
			e := f.Run(db)
			backup := f.backUp(db)
			if tc.connected {
				f.connect()
			}
			before := f.holdings()
			deleted, err := tc.delete(f)
			if err != nil {
				t.Fatal(err)
			}
			if tc.connected {
				tc.storage(f)
				if got := f.backup(backup.ID); deleted != 0 || f.holdings() != before || got.State != storage.BlockVolumeSnapshotReady || got.ExpiresAt != nil {
					t.Fatalf("deleted %d databases and left %+v with backup %+v, want %+v and the backup untouched", deleted, f.holdings(), got, before)
				}
				return
			}
			if deleted != 2 || f.holdings() != (holdings{}) {
				t.Fatalf("deleted %d databases and left %+v, want both gone", deleted, f.holdings())
			}
			f.End(e)
			tc.storage(f)
			if len(f.ec2.Volumes()) != 0 || len(f.ec2.Snapshots()) != 0 {
				t.Fatalf("EC2 still holds volumes %+v and snapshots %+v", f.ec2.Volumes(), f.ec2.Snapshots())
			}
		})
	}
}

func (f *fixture) takeBackups() databases.Pass {
	f.t.Helper()
	pass, err := f.databases.TakeBackups(f.t.Context(), f.logger)
	if err != nil {
		f.t.Fatalf("take backups = %+v, %v", pass, err)
	}
	return pass
}

func TestADatabaseKeepsTheNewestBackupsItsPlanAllows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	unmounted := func(when string) {
		t.Helper()
		if pass := f.takeBackups(); pass.Requested != 0 {
			t.Fatalf("%s the database was asked for %d backups", when, pass.Requested)
		}
		if _, err := f.databases.CreateBackup(t.Context(), f.ws, db.ID); !errors.Is(err, storage.ErrBlockVolumeNotSnapshottable) {
			t.Fatalf("%s a manual backup = %v, want it refused: the volume holds nothing", when, err)
		}
		f.Passes()
		if len(f.backups()) != 0 || len(f.ec2.Snapshots()) != 0 {
			t.Fatalf("%s backups %+v and EC2 snapshots %+v exist", when, f.backups(), f.ec2.Snapshots())
		}
	}
	unmounted("with no volume in EC2 yet")
	e := f.Place(db)
	if len(f.ec2.Volumes()) != 1 {
		t.Fatalf("EC2 holds volumes %+v, want the database's", f.ec2.Volumes())
	}
	unmounted("with its volume attached and never mounted")
	f.Serve(e)
	schedulers := make(chan int, 4)
	for range cap(schedulers) {
		go func() {
			pass, err := f.databases.TakeBackups(t.Context(), f.logger)
			if err != nil {
				t.Error(err)
			}
			schedulers <- pass.Requested
		}()
	}
	requested := 0
	for range cap(schedulers) {
		requested += <-schedulers
	}
	if requested != 1 {
		t.Fatalf("schedulers running at once asked a serving database with no backup for %d, want one", requested)
	}
	f.Passes()
	if pass := f.takeBackups(); pass.Requested != 0 || pass.Expired != 0 {
		t.Fatalf("with a fresh backup the pass = %+v, want nothing asked for and nothing expired", pass)
	}
	scheduled := f.backups()
	if len(scheduled) != 1 || scheduled[0].Kind != storage.BlockVolumeSnapshotScheduled || scheduled[0].State != storage.BlockVolumeSnapshotReady ||
		scheduled[0].Database != uuid.UUID(db.ID) || scheduled[0].DatabaseName != db.Name {
		t.Fatalf("backups = %+v, want the one scheduled backup of the database ready", scheduled)
	}
	if _, err := f.databases.CreateBackup(t.Context(), f.ws, db.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.databases.CreateBackup(t.Context(), f.ws, db.ID); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("a second backup while one is being taken = %v, want a conflict", err)
	}
	f.Passes()
	keep := f.keptBackups()
	for len(f.backups()) <= keep {
		if pass := f.takeBackups(); pass.Expired != 0 {
			t.Fatalf("with %d backups of the %d its plan keeps the pass = %+v, want none expired", len(f.backups()), keep, pass)
		}
		f.backUp(db)
	}
	if pass := f.takeBackups(); pass.Expired != 1 {
		t.Fatalf("with one backup more than the %d its plan keeps the pass = %+v, want the oldest expired", keep, pass)
	}
	f.Passes()
	latest := f.backups()
	if len(latest) != keep || len(f.ec2.Snapshots()) != keep ||
		slices.ContainsFunc(latest, func(b databases.Backup) bool { return b.ID == scheduled[0].ID }) {
		t.Fatalf("backups = %+v and EC2 snapshots %+v, want the %d newest, without the scheduled one they replaced", latest, f.ec2.Snapshots(), keep)
	}
	of, err := f.databases.ListBackups(t.Context(), f.ws, &db.ID, "", 100)
	other := databases.ID(uuid.New())
	none, otherErr := f.databases.ListBackups(t.Context(), f.ws, &other, "", 100)
	if err != nil || otherErr != nil || len(of.Snapshots) != keep || len(none.Snapshots) != 0 {
		t.Fatalf("the database's backups = %+v, %v and another's = %+v, %v, want the ones it keeps and none", of.Snapshots, err, none.Snapshots, otherErr)
	}
}

func (f *fixture) failVolume(db databases.Database, failing bool) {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, `
update block_volumes
set failure_code = case when $2 then 'grow_failed' end, failure_message = case when $2 then 'EC2 refused the grow' end,
    failed_at = case when $2 then now() end
where id = (select block_volume_id from databases where id = $1)`, uuid.UUID(db.ID), failing)
}

func TestABackupThatFailedOrIsOfAFailedDatabaseReplacesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		options []option
		run     func(t *testing.T, f *fixture, db databases.Database, earlier databases.Backup)
	}{
		{name: "a newer backup that failed", run: func(t *testing.T, f *fixture, db databases.Database, earlier databases.Backup) {
			f.refuseSnapshots()
			if failed := f.backUp(db); failed.State != storage.BlockVolumeSnapshotFailed {
				t.Fatalf("the refused backup is %+v, want it failed", failed)
			}
			if pass := f.takeBackups(); pass.Expired != 0 {
				t.Fatalf("a failed newer backup expired %d", pass.Expired)
			}
			if got := f.backup(earlier.ID); got.State != storage.BlockVolumeSnapshotReady || got.ExpiresAt != nil {
				t.Fatalf("the earlier backup is %+v after a newer one failed, want it kept", got)
			}
		}},
		{name: "a newer backup of a database that is failed", run: func(t *testing.T, f *fixture, db databases.Database, earlier databases.Backup) {
			for range f.keptBackups() {
				f.backUp(db)
			}
			f.failVolume(db, true)
			if pass := f.takeBackups(); pass.Expired != 0 {
				t.Fatalf("a failed database's newer backups expired %d", pass.Expired)
			}
			if got := f.backup(earlier.ID); got.ExpiresAt != nil {
				t.Fatalf("the earlier backup of a failed database is %+v, want it kept", got)
			}
			f.failVolume(db, false)
			if pass := f.takeBackups(); pass.Expired != 1 {
				t.Fatalf("with the database healthy again the pass = %+v, want the older backup expired", pass)
			}
		}},
		{name: "scheduled backups that keep failing", options: []option{retryBackupsAtOnce},
			run: func(t *testing.T, f *fixture, db databases.Database, earlier databases.Backup) {
				if err := f.databases.DeleteBackup(t.Context(), f.ws, earlier.ID); err != nil {
					t.Fatal(err)
				}
				f.Passes()
				f.refuseSnapshots()
				for range 3 {
					if pass := f.takeBackups(); pass.Requested != 1 {
						t.Fatalf("a database whose last backup failed was asked for %d, want a retry", pass.Requested)
					}
					f.Passes()
				}
				if got := f.backups(); len(got) != 1 || got[0].State != storage.BlockVolumeSnapshotFailed {
					t.Fatalf("backups = %+v, want the one latest failure", got)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, tc.options...)
			db := f.postgres()
			f.Run(db)
			earlier := f.backUp(db)
			tc.run(t, f, db, earlier)
		})
	}
}

func TestAnotherWorkspaceFindsNeitherADatabaseNorItsBackups(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	f.Run(db)
	backup := f.backUp(db)
	rival := identity.WorkspaceID(dbtest.NewWorkspace(t, f.pool, "rival"))
	dbtest.OwnWorkspaces(t, f.pool)
	ctx, size := t.Context(), smallest()
	for name, call := range map[string]func() error{
		"get": func() error { _, err := f.databases.Get(ctx, rival, db.ID); return err },
		"update": func() error {
			_, err := f.databases.Update(ctx, rival, db.ID, databases.UpdateRequest{Size: &size})
			return err
		},
		"start":         func() error { _, err := f.databases.Start(ctx, rival, db.ID); return err },
		"stop":          func() error { _, err := f.databases.Stop(ctx, rival, db.ID); return err },
		"delete":        func() error { _, err := f.databases.Delete(ctx, rival, db.ID, true); return err },
		"backup":        func() error { _, err := f.databases.CreateBackup(ctx, rival, db.ID); return err },
		"get backup":    func() error { _, err := f.databases.GetBackup(ctx, rival, backup.ID); return err },
		"delete backup": func() error { return f.databases.DeleteBackup(ctx, rival, backup.ID) },
		"restore": func() error {
			_, err := f.databases.Restore(ctx, rival, databases.RestoreRequest{Backup: backup.ID, Name: "stolen", Size: size})
			return err
		},
	} {
		if err := call(); apitypes.CodeOf(err) != apitypes.NotFound {
			t.Errorf("%s from another workspace = %v, want not found", name, err)
		}
	}
	listed, err := f.databases.List(ctx, rival, nil, "", 100)
	backups, backupsErr := f.databases.ListBackups(ctx, rival, &db.ID, "", 100)
	if err != nil || backupsErr != nil || len(listed.Databases) != 0 || len(backups.Snapshots) != 0 {
		t.Fatalf("another workspace lists databases %+v, %v and backups %+v, %v, want none", listed.Databases, err, backups.Snapshots, backupsErr)
	}
	if got, err := f.databases.GetBackup(ctx, f.ws, backup.ID); err != nil || got.ID != backup.ID || f.get(db.ID).Status.Phase != databases.PhaseReady {
		t.Fatalf("after the other workspace's calls the backup = %+v, %v and the database is %+v, want both untouched", got, err, f.get(db.ID).Status)
	}
}

func TestStatusNamesWhyADatabaseIsNotServing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		arrange func(f *fixture, db databases.Database)
		phase   databases.Phase
		reason  databases.Reason
	}{
		{name: "newly created", arrange: func(*fixture, databases.Database) {}, phase: databases.PhaseCreating},
		{name: "its owner cannot pay", arrange: func(f *fixture, _ databases.Database) { f.cannotPay() },
			phase: databases.PhaseFailed, reason: databases.ReasonPaymentRequired},
		{name: "its container waits for a host", arrange: func(f *fixture, db databases.Database) {
			dbtest.Exec(f.t, f.pool, `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes)
select $1, w.active_release_id, w.id, 'pending', 1, 1000, 1 << 30 from workloads w where w.id = $2`, uuid.UUID(f.ws), uuid.UUID(db.Workload))
		}, phase: databases.PhaseCreating, reason: databases.ReasonWaitingForHost},
		{name: "its volume is lost", arrange: func(f *fixture, db databases.Database) { f.loseVolume(db) },
			phase: databases.PhaseFailed, reason: databases.ReasonVolumeLost},
		{name: "its volume is failing", arrange: func(f *fixture, db databases.Database) { f.failVolume(db, true) },
			phase: databases.PhaseFailed, reason: databases.ReasonVolumeFailed},
		{name: "its engine keeps failing to start", arrange: func(f *fixture, db databases.Database) {
			dbtest.Exec(f.t, f.pool, `update releases set start_failures = $2 where id = (select active_release_id from workloads where id = $1)`,
				uuid.UUID(db.Workload), execution.StartFailureLimit)
		}, phase: databases.PhaseFailed, reason: databases.ReasonStartFailed},
		{name: "serving", arrange: func(f *fixture, db databases.Database) { f.Run(db) }, phase: databases.PhaseReady},
		{name: "serving on a volume whose grow failed", arrange: func(f *fixture, db databases.Database) { f.Run(db); f.failVolume(db, true) },
			phase: databases.PhaseReady, reason: databases.ReasonVolumeFailed},
		{name: "serving on a volume that is lost", arrange: func(f *fixture, db databases.Database) { f.Run(db); f.loseVolume(db) },
			phase: databases.PhaseFailed, reason: databases.ReasonVolumeLost},
		{name: "its engine's version has no image any more", arrange: func(f *fixture, db databases.Database) {
			dbtest.Exec(f.t, f.pool, `update databases set major_version = major_version + 100 where id = $1`, uuid.UUID(db.ID))
		}, phase: databases.PhaseFailed, reason: databases.ReasonEngineUnsupported},
		{name: "resized while serving", arrange: func(f *fixture, db databases.Database) {
			f.Run(db)
			size := largest()
			if _, err := f.databases.Update(f.t.Context(), f.ws, db.ID, databases.UpdateRequest{Size: &size}); err != nil {
				f.t.Fatal(err)
			}
		}, phase: databases.PhaseStarting, reason: databases.ReasonResizing},
		{name: "starting again", arrange: func(f *fixture, db databases.Database) { f.End(f.Run(db)) }, phase: databases.PhaseStarting},
		{name: "stopped", arrange: func(f *fixture, db databases.Database) {
			if _, err := f.databases.Stop(f.t.Context(), f.ws, db.ID); err != nil {
				f.t.Fatal(err)
			}
		}, phase: databases.PhaseStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			tc.arrange(f, db)
			if got := f.get(db.ID).Status; got.Phase != tc.phase || got.Reason != tc.reason {
				t.Fatalf("status = %+v, want %s %q", got, tc.phase, tc.reason)
			}
		})
	}
}

func TestADatabasesVolumeAndBackupChangesAreAnnouncedAsItsOwn(t *testing.T) {
	t.Parallel()
	type change struct {
		Topic      string `json:"topic"`
		ResourceID string `json:"resource_id"`
	}
	grown := int32(40)
	for _, tc := range []struct {
		name    string
		arrange func(f *fixture, db databases.Database)
		change  func(f *fixture, db databases.Database)
	}{
		{name: "a larger volume is asked for", change: func(f *fixture, db databases.Database) {
			if _, err := f.databases.Update(f.t.Context(), f.ws, db.ID, databases.UpdateRequest{VolumeGiB: &grown}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "its volume reaches the larger size", arrange: func(f *fixture, db databases.Database) {
			if _, err := f.databases.Update(f.t.Context(), f.ws, db.ID, databases.UpdateRequest{VolumeGiB: &grown}); err != nil {
				f.t.Fatal(err)
			}
		}, change: func(f *fixture, db databases.Database) {
			f.Passes()
			if got := f.get(db.ID).Volume; got.SizeGiB != int(grown) {
				f.t.Fatalf("the volume is %d GiB after the passes, want %d", got.SizeGiB, grown)
			}
		}},
		{name: "a backup of it starts", change: func(f *fixture, db databases.Database) {
			if _, err := f.databases.CreateBackup(f.t.Context(), f.ws, db.ID); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "its backup is ready", arrange: func(f *fixture, db databases.Database) {
			if _, err := f.databases.CreateBackup(f.t.Context(), f.ws, db.ID); err != nil {
				f.t.Fatal(err)
			}
		}, change: func(f *fixture, _ databases.Database) { f.Passes() }},
		{name: "high availability is turned on", change: func(f *fixture, db databases.Database) {
			if _, err := f.databases.Update(f.t.Context(), f.ws, db.ID, databases.UpdateRequest{HighAvailability: new(true)}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "its public address is opened", change: func(f *fixture, db databases.Database) {
			if _, err := f.databases.Update(f.t.Context(), f.ws, db.ID, databases.UpdateRequest{Public: new(true)}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "its public address is closed", arrange: func(f *fixture, db databases.Database) {
			if _, err := f.databases.Update(f.t.Context(), f.ws, db.ID, databases.UpdateRequest{Public: new(true)}); err != nil {
				f.t.Fatal(err)
			}
		}, change: func(f *fixture, db databases.Database) {
			if _, err := f.databases.Update(f.t.Context(), f.ws, db.ID, databases.UpdateRequest{Public: new(false)}); err != nil {
				f.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.postgres()
			f.Run(db)
			if tc.arrange != nil {
				tc.arrange(f, db)
			}
			next := dbtest.Listen(t, f.pool, observability.ChannelChanges)
			tc.change(f, db)
			for {
				var event struct {
					Changes []change `json:"changes"`
				}
				if err := json.Unmarshal([]byte(next().Payload), &event); err != nil {
					t.Fatal(err)
				}
				if slices.Contains(event.Changes, change{Topic: "databases", ResourceID: db.ID.String()}) {
					return
				}
			}
		})
	}
}

func TestTwoCreatesOfOneNameAtOnceMakeOneDatabase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	errs := make(chan error, 2)
	for range cap(errs) {
		go func() {
			_, err := f.databases.Create(t.Context(), f.ws, databases.CreateRequest{
				Name: "orders", Engine: apitypes.Postgres, Size: smallest(), Mode: databases.ModeDurable, VolumeGiB: new(int32(20)),
			})
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || apitypes.CodeOf(second) != apitypes.Conflict {
		t.Fatalf("two creates of one name = %v and %v, want one database and one conflict", first, second)
	}
	if got, want := f.holdings(), (holdings{Databases: 1, Volumes: 1, Secrets: 2, Workloads: 1}); got != want {
		t.Fatalf("the workspace holds %+v, want %+v", got, want)
	}
}

func TestAStatusChangeIsAnnouncedOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	announce := func() int {
		t.Helper()
		pass, err := f.databases.AnnounceStatus(t.Context(), f.logger)
		if err != nil {
			t.Fatalf("announce status = %+v, %v", pass, err)
		}
		return pass.Announced
	}
	announce()
	if again := announce(); again != 0 {
		t.Fatalf("an unchanged status was announced %d more times", again)
	}
	next := dbtest.Listen(t, f.pool, databases.Channel)
	f.Run(db)
	if first, again := announce(), announce(); first != 1 || again != 0 {
		t.Fatalf("a database that became ready was announced %d then %d times, want once", first, again)
	}
	if n := next(); n.Payload != db.ID.String() {
		t.Fatalf("the announcement names %q, want database %s", n.Payload, db.ID)
	}
}
