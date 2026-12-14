package storage_test

import (
	"cmp"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/billing/billingtest"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	. "github.com/AmbientWare/lazycloud/internal/storage"
)

const (
	blockRounds    = 12
	firstInstance  = "i-0000000000000000a"
	secondInstance = "i-0000000000000000b"
)

type blockFixture struct {
	*fixture
	emulator *ec2fake.Emulator
	ec2      *ec2fake.EC2
	logger   *slog.Logger
	db       blockDatabase
	lone     bool
}

type blockDatabase struct {
	id, volume, release uuid.UUID
}

func TestWorkspaceDeletionLeavesBlockStorageInAnAccountThePlatformCannotReach(t *testing.T) {
	t.Parallel()
	f := newBlockFixture(t)
	host := f.cloudHost(firstInstance)
	container := f.containerOn(host)
	f.mounted(host, container, f.mustAcquire(host, container))
	err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := f.storage.RequestBlockVolumeSnapshot(t.Context(), tx, BlockVolumeSnapshotRequest{Volume: f.db.volume, Kind: BlockVolumeSnapshotManual})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.passes()
	dbtest.Exec(t, f.pool, `
with owner as (insert into users (email) values ('connected-' || gen_random_uuid() || '@example.test') returning id),
     conn as (insert into cloud_connections (account_id, aws_account_id, phase, waits_in) select id, '123456789012', 'action_required', 'disconnect_draining' from owner returning id),
     moved as (update workspaces set connection_id = (select id from conn) where id = $1),
     backups as (update block_volume_snapshots set connection_id = (select id from conn) where workspace_id = $1)
update block_volumes set connection_id = (select id from conn) where workspace_id = $1`, uuid.UUID(f.ws))
	f.stop(container, "stopped")
	dbtest.Exec(t, f.pool, `update databases set deleted_at = now() where id = $1`, f.db.id)

	var progress DeletionProgress
	for range blockRounds {
		if progress, err = f.storage.DeleteWorkspaceStorage(t.Context(), f.logger, f.ws); err != nil {
			t.Fatal(err)
		}
		f.pass()
	}
	if progress != DeletionDone {
		t.Fatalf("the workspace's storage is not deleted: its volume is %+v", f.volume(f.db.volume))
	}
	if len(f.ec2.Volumes()) != 1 || len(f.ec2.Snapshots()) != 1 {
		t.Fatalf("EC2 holds volumes %+v and snapshots %+v, want the customer's volume and snapshot left in their account", f.ec2.Volumes(), f.ec2.Snapshots())
	}
}

func newBlockFixture(t *testing.T, configure ...func(*BlockVolumeConfig)) *blockFixture {
	t.Helper()
	f := &blockFixture{fixture: newFixture(t, `{}`), emulator: ec2fake.NewEmulator(t), logger: slog.New(slog.DiscardHandler)}
	f.ec2 = ec2fake.New(f.emulator)
	f.cfg.BlockVolumes = BlockVolumeConfig{
		Fleet: "lazycloud-test", Endpoint: f.emulator.URL(), BlockedGrace: time.Hour, DetachForceAfter: time.Hour,
		AWS: &aws.Config{
			Region:      "us-east-2",
			Credentials: credentials.NewStaticCredentialsProvider("AKIAPLATFORM0000TEST", "platform-secret", ""),
			Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
		},
	}
	for _, change := range configure {
		change(&f.cfg.BlockVolumes)
	}
	f.storage = NewStorage(f.pool, f.cfg, compute.NewCompute(f.pool, nil, compute.Config{}))
	f.db = f.database("orders", BlockVolumeSpec{SizeGiB: 20, IOPS: 3000, Throughput: 125})
	return f
}

func (f *blockFixture) database(name string, spec BlockVolumeSpec) blockDatabase {
	f.t.Helper()
	return f.node(name, nil, spec)
}

func (f *blockFixture) node(name string, replicaOf *uuid.UUID, spec BlockVolumeSpec) blockDatabase {
	f.t.Helper()
	var volume uuid.UUID
	err := pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error {
		var err error
		volume, err = f.storage.CreateBlockVolume(f.t.Context(), tx, f.ws, spec)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	rows := dbtest.NewDatabase(f.t, f.pool, dbtest.Database{
		Workspace: uuid.UUID(f.ws), Name: name, ReplicaOf: replicaOf, Volume: &dbtest.BlockVolume{ID: &volume},
	})
	return blockDatabase{id: rows.ID, volume: volume, release: rows.Release}
}

func (f *blockFixture) cloudHost(instance string) compute.HostID { return f.hostOf(&f.db, instance) }

func (f *blockFixture) hostOf(db *blockDatabase, instance string) compute.HostID {
	f.t.Helper()
	token := make([]byte, 32)
	_, _ = rand.Read(token)
	host := dbtest.One[uuid.UUID](f.t, f.pool, `insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, region, availability_zone,
			instance_id, boot_id, market, database_pool)
		values ($1, $2, 'online', 1000, 1000, 'us-east-2', 'us-east-2a', $1, 'first boot', 'on_demand', $3) returning id`, instance, token, db != nil)
	f.ec2.Add(ec2fake.Instance{ID: instance, State: "running"}, host.String())
	return compute.HostID(host)
}

func (f *blockFixture) containerOf(db blockDatabase, host compute.HostID) uuid.UUID {
	f.t.Helper()
	return dbtest.One[uuid.UUID](f.t, f.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
		values ($1, $2, (select workload_id from releases where id = $2), 'starting', $3, 1, 1000, 1000) returning id`,
		uuid.UUID(f.ws), db.release, uuid.UUID(host))
}

func (f *blockFixture) containerOn(host compute.HostID) uuid.UUID { return f.containerOf(f.db, host) }

func (f *blockFixture) lose(host compute.HostID) {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, `update hosts set state = 'lost' where id = $1`, uuid.UUID(host))
}

func (f *blockFixture) confirmTerminated(host compute.HostID) {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, `update hosts set state = 'retired', instance_terminated_at = now() where id = $1`, uuid.UUID(host))
}

func (f *blockFixture) terminate(host compute.HostID) {
	f.t.Helper()
	f.confirmTerminated(host)
	f.ec2.Set(firstInstance, func(i *ec2fake.Instance) { i.State = "terminated" })
}

func (f *blockFixture) pass() {
	f.t.Helper()
	if f.lone {
		f.lonePass()
	} else if _, err := f.storage.ActuateBlockVolumes(f.t.Context(), f.pool, f.logger); err != nil {
		f.t.Fatal(err)
	}
	f.ec2.Settle()
}

func (f *blockFixture) lonePass() {
	f.t.Helper()
	before := f.pool.Stat().AcquireCount()
	if _, err := f.storage.ActuateBlockVolumes(f.t.Context(), f.pool, f.logger); err != nil {
		f.t.Fatal(err)
	}
	if took := f.pool.Stat().AcquireCount() - before; took != 1 {
		f.t.Fatalf("the pass took %d pool connections, want only the one that holds its lock", took)
	}
}

func (f *blockFixture) passes() {
	f.t.Helper()
	for range blockRounds {
		f.pass()
	}
}

func (f *blockFixture) acquire(host compute.HostID, container uuid.UUID) (BlockVolumeGrant, error) {
	f.t.Helper()
	var grant BlockVolumeGrant
	var err error
	for range blockRounds {
		if grant, err = f.storage.AcquireBlockVolume(f.t.Context(), host, container); err == nil {
			return grant, nil
		}
		if _, busy := errors.AsType[*BlockVolumeBusyError](err); !busy {
			f.t.Fatalf("acquire: %v", err)
		}
		f.pass()
	}
	return grant, err
}

func (f *blockFixture) mustAcquire(host compute.HostID, container uuid.UUID) BlockVolumeGrant {
	f.t.Helper()
	grant, err := f.acquire(host, container)
	if err != nil {
		f.t.Fatalf("acquire: %v", err)
	}
	return grant
}

func (f *blockFixture) mounted(host compute.HostID, container uuid.UUID, grant BlockVolumeGrant) {
	f.t.Helper()
	if err := f.storage.ReportBlockVolumeMounted(f.t.Context(), host, container, grant.Epoch); err != nil {
		f.t.Fatal(err)
	}
}

func (f *blockFixture) release(host compute.HostID, container uuid.UUID, grant BlockVolumeGrant) {
	f.t.Helper()
	f.stop(container, "stopped")
	if err := f.storage.ReleaseBlockVolume(f.t.Context(), host, container, grant.Epoch); err != nil {
		f.t.Fatal(err)
	}
}

type blockVolume struct {
	EC2VolumeID string
	State       BlockVolumeState
	SizeGiB     int32
	Wait        *BlockVolumeWait
	Failure     *blockFailure
	Holder      *uuid.UUID
	Formatted   bool
}

type blockFailure struct {
	Code    BlockVolumeFailureCode
	Message string
}

func (f *blockFixture) volume(id uuid.UUID) blockVolume {
	f.t.Helper()
	var v blockVolume
	var code, message *string
	if err := f.pool.QueryRow(f.t.Context(), `select coalesce(ec2_volume_id, ''), state, size_gib, wait, failure_code, failure_message,
			case when released_at is null then holder_container_id end, formatted_at is not null
		from block_volumes where id = $1`, id).Scan(&v.EC2VolumeID, &v.State, &v.SizeGiB, &v.Wait, &code, &message, &v.Holder, &v.Formatted); err != nil {
		f.t.Fatal(err)
	}
	if code != nil && message != nil {
		v.Failure = &blockFailure{Code: BlockVolumeFailureCode(*code), Message: *message}
	}
	return v
}

func (f *blockFixture) ec2Volume(id string) ec2fake.Volume {
	f.t.Helper()
	for _, v := range f.ec2.Volumes() {
		if v.ID == id {
			return v
		}
	}
	f.t.Fatalf("EC2 holds no volume %s", id)
	return ec2fake.Volume{}
}

func (f *blockFixture) attachedTo(id string) string {
	f.t.Helper()
	if a := f.ec2Volume(id).Attachment; a != nil {
		return a.Instance
	}
	return ""
}

func TestBlockVolumeHasOneWriter(t *testing.T) {
	t.Parallel()
	type holding struct {
		f      *blockFixture
		host   compute.HostID
		holder uuid.UUID
		grant  BlockVolumeGrant
	}
	for _, tc := range []struct {
		name      string
		unmounted bool
		sameHost  bool
		change    func(h holding)
		granted   bool
	}{
		{name: "the holder runs", change: func(holding) {}},
		{name: "the holder runs and the same host asks", sameHost: true, change: func(holding) {}},
		{name: "the holder stopped and has not released", change: func(h holding) { h.f.stop(h.holder, "stopped") }},
		{name: "the holder stopped, has not released and the same host asks on the same boot", sameHost: true, change: func(h holding) {
			h.f.stop(h.holder, "stopped")
		}},
		{name: "the holder's host is lost", change: func(h holding) {
			h.f.stop(h.holder, "host_lost")
			h.f.lose(h.host)
		}},
		{name: "the holder's instance still runs and EC2 shows the volume detached", change: func(h holding) {
			h.f.stop(h.holder, "host_lost")
			h.f.lose(h.host)
			h.f.ec2.SetVolume(h.grant.EC2VolumeID, func(v *ec2fake.Volume) { v.Attachment, v.State = nil, "available" })
		}},
		{name: "the holder runs and never reported the volume mounted", unmounted: true, sameHost: true, change: func(holding) {}},
		{name: "the holder released and the same host asks", sameHost: true, granted: true, change: func(h holding) {
			h.f.release(h.host, h.holder, h.grant)
		}},
		{name: "the holder stopped without reporting the volume mounted and the same host asks", unmounted: true, sameHost: true, granted: true, change: func(h holding) {
			h.f.stop(h.holder, "stopped")
		}},
		{name: "the holder mounted after a reboot, stopped and has not released", unmounted: true, sameHost: true, change: func(h holding) {
			dbtest.Exec(h.f.t, h.f.pool, `update hosts set boot_id = 'second boot' where id = $1`, uuid.UUID(h.host))
			if again, err := h.f.storage.AcquireBlockVolume(h.f.t.Context(), h.host, h.holder); err != nil || again != h.grant {
				h.f.t.Fatalf("the holder's acquire after the reboot = %+v, %v, want %+v", again, err, h.grant)
			}
			h.f.mounted(h.host, h.holder, h.grant)
			h.f.stop(h.holder, "stopped")
		}},
		{name: "the holder stopped and the same host asks after a new boot", sameHost: true, granted: true, change: func(h holding) {
			h.f.stop(h.holder, "stopped")
			dbtest.Exec(h.f.t, h.f.pool, `update hosts set boot_id = 'second boot' where id = $1`, uuid.UUID(h.host))
		}},
		{name: "the holder's instance is terminated and EC2 shows the volume detached", granted: true, change: func(h holding) {
			h.f.stop(h.holder, "host_lost")
			h.f.terminate(h.host)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t)
			first := f.cloudHost(firstInstance)
			holder := f.containerOn(first)
			held := f.mustAcquire(first, holder)
			if again, err := f.storage.AcquireBlockVolume(t.Context(), first, holder); err != nil || again != held {
				t.Fatalf("the holder's repeated acquire = %+v, %v, want %+v", again, err, held)
			}
			if !tc.unmounted {
				f.mounted(first, holder, held)
			}
			tc.change(holding{f, first, holder, held})

			asker, instance := first, firstInstance
			if !tc.sameHost {
				asker, instance = f.cloudHost(secondInstance), secondInstance
			}
			next := f.containerOn(asker)
			grant, err := f.acquire(asker, next)
			if !tc.granted {
				busy, _ := errors.AsType[*BlockVolumeBusyError](err)
				if busy == nil || busy.Reason != BlockVolumeHeld {
					t.Fatalf("acquire = %+v, %v, want the volume held", grant, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			if grant.Epoch <= held.Epoch || grant.EC2VolumeID != held.EC2VolumeID || grant.FormatAllowed != tc.unmounted {
				t.Fatalf("grant = %+v after %+v, want the same volume under a later epoch, formatted only once mounted", grant, held)
			}
			if got := f.attachedTo(grant.EC2VolumeID); got != instance {
				t.Fatalf("the volume is attached to %q, want the new holder's instance %s", got, instance)
			}
			if again, err := f.storage.AcquireBlockVolume(t.Context(), asker, next); err != nil || again != grant {
				t.Fatalf("a repeated acquire = %+v, %v, want %+v", again, err, grant)
			}
			if err := f.storage.ReleaseBlockVolume(t.Context(), first, holder, held.Epoch); !errors.Is(err, ErrStaleBlockVolumeLease) {
				t.Fatalf("the former holder's release = %v, want a stale lease", err)
			}
		})
	}
}

func TestTheHostABlockVolumeAttachesToIsWoken(t *testing.T) {
	t.Parallel()
	f := newBlockFixture(t)
	host := f.cloudHost(firstInstance)
	woken := dbtest.Listen(t, f.pool, database.ChannelHost)
	f.mustAcquire(host, f.containerOn(host))
	for woken().Payload != host.String() {
	}
}

func TestBlockVolumeGoesOnlyToABootedPoolHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		host func(f *blockFixture) compute.HostID
		want error
	}{
		{name: "a host outside the database pool", want: ErrNoBlockVolume, host: func(f *blockFixture) compute.HostID {
			return f.hostOf(nil, firstInstance)
		}},
		{name: "the database's host before it reported a boot", want: ErrHostBootUnknown, host: func(f *blockFixture) compute.HostID {
			host := f.cloudHost(firstInstance)
			dbtest.Exec(f.t, f.pool, `update hosts set boot_id = '' where id = $1`, uuid.UUID(host))
			return host
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t)
			host := tc.host(f)
			container := f.containerOn(host)
			for range blockRounds {
				if grant, err := f.storage.AcquireBlockVolume(t.Context(), host, container); !errors.Is(err, tc.want) {
					t.Fatalf("acquire = %+v, %v, want %v", grant, err, tc.want)
				}
				f.pass()
			}
			if v := f.volume(f.db.volume); v.Holder != nil {
				t.Fatalf("the volume = %+v, want no holder", v)
			}
		})
	}
}

func TestBlockVolumeEC2DoesNotListIsLostOnlyAfterRepeatedChecks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		lostAfter time.Duration
		lost      bool
	}{
		{name: "within the floor", lostAfter: time.Hour},
		{name: "past the floor", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t, func(c *BlockVolumeConfig) { c.LostAfter = tc.lostAfter })
			host := f.cloudHost(firstInstance)
			container := f.containerOn(host)
			f.ec2.HideNewVolumes = true
			var err error
			for range blockRounds {
				if _, err = f.storage.AcquireBlockVolume(t.Context(), host, container); err == nil {
					t.Fatal("acquired a volume EC2 does not list")
				}
				f.pass()
			}
			v := f.volume(f.db.volume)
			switch {
			case len(f.ec2.Volumes()) != 1:
				t.Fatalf("EC2 holds %+v, want the one volume made for the row", f.ec2.Volumes())
			case tc.lost && (v.State != BlockVolumeLost || v.Failure == nil || v.Failure.Code != BlockVolumeNotFound || !errors.Is(err, ErrBlockVolumeLost)):
				t.Fatalf("the volume = %+v with failure %+v and acquire %v, want it lost with the reason recorded", v, v.Failure, err)
			case !tc.lost && (v.State != BlockVolumeCreating || v.Failure != nil):
				t.Fatalf("the volume = %+v with failure %+v, want it still creating", v, v.Failure)
			}

			f.ec2.SetVolume(f.ec2.Volumes()[0].ID, func(v *ec2fake.Volume) { v.Hidden = false })
			f.passes()
			grant := f.mustAcquire(host, container)
			if volumes := f.ec2.Volumes(); len(volumes) != 1 || volumes[0].ID != grant.EC2VolumeID || f.volume(f.db.volume).Failure != nil {
				t.Fatalf("EC2 holds %+v and the row %+v, want the listed volume granted with no failure", volumes, f.volume(f.db.volume))
			}
		})
	}
}

func TestBlockVolumeMountReportNeedsTheCurrentLease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		report func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) error
	}{
		{name: "after the holder released", report: func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) error {
			f.release(host, holder, grant)
			return f.storage.ReportBlockVolumeMounted(f.t.Context(), host, holder, grant.Epoch)
		}},
		{name: "after another container took the volume", report: func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) error {
			f.release(host, holder, grant)
			f.mustAcquire(host, f.containerOn(host))
			return f.storage.ReportBlockVolumeMounted(f.t.Context(), host, holder, grant.Epoch)
		}},
		{name: "with an epoch the holder was not given", report: func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) error {
			return f.storage.ReportBlockVolumeMounted(f.t.Context(), host, holder, grant.Epoch+1)
		}},
		{name: "from a host the volume is not on", report: func(f *blockFixture, _ compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) error {
			return f.storage.ReportBlockVolumeMounted(f.t.Context(), f.cloudHost(secondInstance), holder, grant.Epoch)
		}},
		{name: "after the holder stopped", report: func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) error {
			f.stop(holder, "stopped")
			return f.storage.ReportBlockVolumeMounted(f.t.Context(), host, holder, grant.Epoch)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t)
			host := f.cloudHost(firstInstance)
			holder := f.containerOn(host)
			grant := f.mustAcquire(host, holder)
			if err := tc.report(f, host, holder, grant); !errors.Is(err, ErrStaleBlockVolumeLease) {
				t.Fatalf("the mount report = %v, want a stale lease", err)
			}
			if v := f.volume(f.db.volume); v.Formatted {
				t.Fatal("a refused mount report marked the volume formatted")
			}
		})
	}
}

func TestBlockVolumeWithASnapshotBehindItIsNeverFormatted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		volume func(f *blockFixture, host compute.HostID) blockDatabase
	}{
		{name: "restored from a backup", volume: func(f *blockFixture, host compute.HostID) blockDatabase {
			source := f.containerOn(host)
			grant := f.mustAcquire(host, source)
			f.mounted(host, source, grant)
			var backup uuid.UUID
			err := pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error {
				var err error
				backup, err = f.storage.RequestBlockVolumeSnapshot(f.t.Context(), tx, BlockVolumeSnapshotRequest{
					Volume: f.db.volume, Kind: BlockVolumeSnapshotManual,
				})
				return err
			})
			if err != nil {
				f.t.Fatal(err)
			}
			f.passes()
			restored := f.database("restored", BlockVolumeSpec{SizeGiB: 20, IOPS: 3000, Throughput: 125, RestoreFrom: &backup})
			if err := f.storage.DeleteBlockVolumeSnapshot(f.t.Context(), f.ws, backup); err == nil {
				f.t.Fatal("deleted a backup a volume is still being made from")
			}
			return restored
		}},
		{name: "reported by EC2 as made from a snapshot", volume: func(f *blockFixture, host compute.HostID) blockDatabase {
			container := f.containerOn(host)
			for len(f.ec2.Volumes()) == 0 {
				if _, err := f.storage.AcquireBlockVolume(f.t.Context(), host, container); err == nil {
					f.t.Fatal("acquired a volume before EC2 made it")
				}
				if _, err := f.storage.ActuateBlockVolumes(f.t.Context(), f.pool, f.logger); err != nil {
					f.t.Fatal(err)
				}
			}
			f.ec2.SetVolume(f.ec2.Volumes()[0].ID, func(v *ec2fake.Volume) { v.SnapshotID = "snap-0000000000000000f" })
			f.stop(container, "stopped")
			return f.db
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t)
			db := tc.volume(f, f.cloudHost(firstInstance))
			host := f.hostOf(&db, secondInstance)
			grant := f.mustAcquire(host, f.containerOf(db, host))
			if grant.FormatAllowed {
				t.Fatalf("grant = %+v, want formatting refused for a volume that holds a snapshot's data", grant)
			}
			if made := f.ec2Volume(grant.EC2VolumeID); made.SnapshotID == "" {
				t.Fatalf("EC2 volume %+v was not made from a snapshot", made)
			}
		})
	}
}

func TestBlockVolumeCreatedBeforeACrashIsAdoptedByTag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		after func(f *blockFixture, host compute.HostID, container uuid.UUID)
	}{
		{name: "then acquired", after: func(f *blockFixture, host compute.HostID, container uuid.UUID) {
			grant := f.mustAcquire(host, container)
			volumes := f.ec2.Volumes()
			if len(volumes) != 1 || volumes[0].ID != grant.EC2VolumeID {
				f.t.Fatalf("EC2 holds %+v, want only the granted volume %s", volumes, grant.EC2VolumeID)
			}
			tags := volumes[0].Tags
			if tags["lazycloud:workspace"] != f.ws.String() || tags["lazycloud:database"] != f.db.id.String() {
				f.t.Fatalf("the volume's tags %v do not name its workspace and database", tags)
			}
		}},
		{name: "then deleted", after: func(f *blockFixture, _ compute.HostID, container uuid.UUID) {
			f.stop(container, "stopped")
			err := pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(f.t.Context(), `update databases set deleted_at = now() where id = $1`, f.db.id); err != nil {
					return err
				}
				return f.storage.DeleteBlockVolume(f.t.Context(), tx, f.db.volume)
			})
			if err != nil {
				f.t.Fatal(err)
			}
			f.passes()
			billingtest.Meter(f.t, f.pool)
			f.passes()
			if dbtest.One[bool](f.t, f.pool, `select exists (select 1 from block_volumes where id = $1)`, f.db.volume) {
				f.t.Fatal("the volume row remains, want it gone")
			}
			if volumes := f.ec2.Volumes(); len(volumes) != 0 {
				f.t.Fatalf("EC2 still holds %+v", volumes)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t)
			host := f.cloudHost(firstInstance)
			container := f.containerOn(host)
			create := f.emulator.Handler("CreateVolume")
			f.emulator.On("CreateVolume", func(call ec2fake.Call) ec2fake.Reply {
				create(call)
				f.emulator.On("CreateVolume", create)
				return ec2fake.Reply{}
			})
			for len(f.ec2.Volumes()) == 0 {
				if _, err := f.storage.AcquireBlockVolume(t.Context(), host, container); err == nil {
					t.Fatal("acquired a volume EC2 never reported")
				}
				f.pass()
			}
			if v := f.volume(f.db.volume); v.State != BlockVolumeCreating {
				t.Fatalf("the volume = %+v, want it creating with the create's answer lost", v)
			}
			tc.after(f, host, container)
		})
	}
}

func TestBlockVolumeThrottlingIsAWaitNotAFailure(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"DescribeVolumes", "CreateVolume", "AttachVolume"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t)
			host := f.cloudHost(firstInstance)
			container := f.containerOn(host)
			f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
				return ec2fake.Error(http.StatusServiceUnavailable, "RequestLimitExceeded", "Request limit exceeded."), call.Action == action
			}
			if grant, err := f.acquire(host, container); err == nil {
				t.Fatalf("acquired %+v while EC2 throttled %s", grant, action)
			}
			if v := f.volume(f.db.volume); v.Wait == nil || *v.Wait != BlockVolumeThrottled || v.Failure != nil {
				t.Fatalf("the throttled volume waits for %v with failure %+v, want a throttled wait and no failure", v.Wait, v.Failure)
			}

			f.ec2.Refuse = nil
			f.mustAcquire(host, container)
			if v := f.volume(f.db.volume); v.Wait != nil || v.Failure != nil {
				t.Fatalf("the granted volume = %+v, want no wait and no failure", v)
			}
		})
	}
}

func TestBlockVolumeThatCannotLeaveItsHostRecordsWhy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(f *blockFixture, host compute.HostID)
		code   BlockVolumeFailureCode
		state  BlockVolumeState
	}{
		{name: "the lost host's instance is never confirmed terminated", code: BlockVolumeHostNotTerminated, change: func(f *blockFixture, host compute.HostID) {
			f.lose(host)
		}},
		{name: "the instance is terminated and EC2 never finishes the detach", code: BlockVolumeStillAttached, state: BlockVolumeDetaching, change: func(f *blockFixture, host compute.HostID) {
			f.confirmTerminated(host)
			f.ec2.SetVolume(f.volume(f.db.volume).EC2VolumeID, func(v *ec2fake.Volume) { v.Busy = true })
		}},
		{name: "the account refuses the platform", code: "UnauthorizedOperation", change: func(f *blockFixture, host compute.HostID) {
			f.lose(host)
			f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
				return ec2fake.Error(http.StatusForbidden, "UnauthorizedOperation", "You are not authorized to perform this operation."), call.Action == "DescribeVolumes"
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t, func(c *BlockVolumeConfig) { c.BlockedGrace = 0 })
			first := f.cloudHost(firstInstance)
			holder := f.containerOn(first)
			held := f.mustAcquire(first, holder)
			f.mounted(first, holder, held)
			f.stop(holder, "host_lost")
			tc.change(f, first)

			second := f.cloudHost(secondInstance)
			next := f.containerOn(second)
			if grant, err := f.acquire(second, next); err == nil {
				t.Fatalf("acquired %+v from a host the volume cannot reach", grant)
			}
			v := f.volume(f.db.volume)
			want := cmp.Or(tc.state, BlockVolumeAttached)
			if v.Failure == nil || v.Failure.Code != tc.code || v.Failure.Message == "" || v.State != want {
				t.Fatalf("the volume = %+v with failure %+v, want it %s and failing as %s with a reason", v, v.Failure, want, tc.code)
			}

			f.ec2.Refuse = nil
			f.terminate(first)
			f.ec2.Settle()
			f.mustAcquire(second, next)
			if v := f.volume(f.db.volume); v.Failure != nil {
				t.Fatalf("the granted volume keeps failure %+v", v.Failure)
			}
		})
	}
}

func TestBlockVolumeLeavesARunningHostOnlyOnceItsHolderReleasedOrItsInstanceEnded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		busy       bool
		forceAfter time.Duration
		change     func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant)
		stays      BlockVolumeState
	}{
		{name: "the holder released", forceAfter: time.Hour, change: func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) {
			f.release(host, holder, grant)
		}},
		{name: "the holder released and EC2 has not finished the detach before DetachForceAfter", busy: true, forceAfter: time.Hour, stays: BlockVolumeDetaching,
			change: func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) {
				f.release(host, holder, grant)
			}},
		{name: "the holder released and EC2 has not finished the detach after DetachForceAfter", busy: true,
			change: func(f *blockFixture, host compute.HostID, holder uuid.UUID, grant BlockVolumeGrant) {
				f.release(host, holder, grant)
			}},
		{name: "the instance is terminated and EC2 has not finished the detach after DetachForceAfter", busy: true,
			change: func(f *blockFixture, host compute.HostID, holder uuid.UUID, _ BlockVolumeGrant) {
				f.stop(holder, "host_lost")
				f.confirmTerminated(host)
			}},
		{name: "the holder never released and its host went silent", busy: true, stays: BlockVolumeAttached,
			change: func(f *blockFixture, host compute.HostID, holder uuid.UUID, _ BlockVolumeGrant) {
				f.stop(holder, "host_lost")
				f.lose(host)
			}},
		{name: "the holder was stopped and never released", busy: true, stays: BlockVolumeAttached,
			change: func(f *blockFixture, _ compute.HostID, holder uuid.UUID, _ BlockVolumeGrant) {
				f.stop(holder, "stopped")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t, func(c *BlockVolumeConfig) { c.DetachForceAfter = tc.forceAfter })
			first := f.cloudHost(firstInstance)
			holder := f.containerOn(first)
			held := f.mustAcquire(first, holder)
			f.mounted(first, holder, held)
			f.ec2.SetVolume(held.EC2VolumeID, func(v *ec2fake.Volume) { v.Busy = tc.busy })
			tc.change(f, first, holder, held)

			second := f.cloudHost(secondInstance)
			grant, err := f.acquire(second, f.containerOn(second))
			if tc.stays != "" {
				if v := f.volume(f.db.volume); err == nil || v.State != tc.stays || f.attachedTo(held.EC2VolumeID) != firstInstance {
					t.Fatalf("acquire = %+v, %v with the volume %s; want it %s on its first host", grant, err, v.State, tc.stays)
				}
				return
			}
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			if grant.EC2VolumeID != held.EC2VolumeID || grant.Epoch <= held.Epoch || grant.FormatAllowed {
				t.Fatalf("grant = %+v after %+v, want the same formatted volume under a later epoch", grant, held)
			}
			if got := f.attachedTo(grant.EC2VolumeID); got != secondInstance {
				t.Fatalf("the volume is attached to %q, want %s", got, secondInstance)
			}
			if err := f.storage.ReleaseBlockVolume(t.Context(), first, holder, held.Epoch); !errors.Is(err, ErrStaleBlockVolumeLease) {
				t.Fatalf("the former holder's release = %v, want a stale lease", err)
			}
		})
	}
}

func TestBlockVolumeGrowsOnceItsHolderMountsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		refusal string
		wait    BlockVolumeWait
	}{
		{name: "at once"},
		{name: "after EC2 refuses another modification so soon", refusal: "VolumeModificationRateExceeded", wait: BlockVolumeThrottled},
		{name: "after the account's storage quota is raised", refusal: "VolumeLimitExceeded", wait: BlockVolumeQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBlockFixture(t, func(c *BlockVolumeConfig) { c.ThrottlePause = time.Hour })
			host := f.cloudHost(firstInstance)
			container := f.containerOn(host)
			grant := f.mustAcquire(host, container)
			if held, err := f.storage.HostBlockVolumes(t.Context(), host); err != nil || len(held) != 0 {
				t.Fatalf("before its holder mounts it the host's volumes = %+v, %v, want none to grow", held, err)
			}
			f.mounted(host, container, grant)
			grown := f.volume(f.db.volume).SizeGiB * 2
			if tc.refusal != "" {
				f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
					return ec2fake.Error(http.StatusBadRequest, tc.refusal, "refused"), call.Action == "ModifyVolume"
				}
			}
			if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
				return f.storage.GrowBlockVolume(t.Context(), tx, f.db.volume, grown)
			}); err != nil {
				t.Fatal(err)
			}
			if tc.refusal != "" {
				f.passes()
				if v := f.volume(f.db.volume); v.Wait == nil || *v.Wait != tc.wait || v.Failure != nil || v.SizeGiB == grown {
					t.Fatalf("the refused volume = %+v, want it waiting as %s at its old size with no failure", v, tc.wait)
				}
				f.ec2.Refuse = nil
			}
			f.passes()
			held, err := f.storage.HostBlockVolumes(t.Context(), host)
			if err != nil || len(held) != 1 || held[0].SizeGiB != grown || held[0].Container != container || held[0].Epoch != grant.Epoch {
				t.Fatalf("the host's volumes = %+v, %v, want the holder's volume at %d GiB", held, err, grown)
			}
			if v := f.volume(f.db.volume); v.State != BlockVolumeAttached || v.Wait != nil || int32(f.ec2Volume(grant.EC2VolumeID).SizeGiB) != grown {
				t.Fatalf("the volume = %+v over EC2's %+v, want both grown and still held", v, f.ec2Volume(grant.EC2VolumeID))
			}
		})
	}
}

func TestBlockVolumeShowsAFilesystemItsHolderCouldNotGrowUntilItGrows(t *testing.T) {
	t.Parallel()
	f := newBlockFixture(t)
	host := f.cloudHost(firstInstance)
	container := f.containerOn(host)
	grant := f.mustAcquire(host, container)
	f.mounted(host, container, grant)
	record := func(epoch int64, failure *string) error {
		return f.storage.RecordBlockVolumeGrowFailure(t.Context(), host, container, epoch, failure)
	}
	refused := "resize2fs refused"
	if err := record(grant.Epoch+1, &refused); !errors.Is(err, ErrStaleBlockVolumeLease) {
		t.Fatalf("a failure reported at an epoch the holder was not given = %v, want a stale lease", err)
	}
	if err := record(grant.Epoch, &refused); err != nil {
		t.Fatal(err)
	}
	f.passes()
	if v := f.volume(f.db.volume); v.Failure == nil || v.Failure.Code != BlockVolumeFilesystemNotGrown || v.State != BlockVolumeAttached {
		t.Fatalf("after its holder could not grow the filesystem the volume = %+v, want it attached and saying so", v)
	}
	if err := record(grant.Epoch, nil); err != nil {
		t.Fatal(err)
	}
	if v := f.volume(f.db.volume); v.Failure != nil {
		t.Fatalf("after its holder grew the filesystem the volume still fails as %s", v.Failure.Code)
	}
}

func TestBlockVolumeDeletionWaitsForItsFinalSnapshot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fails bool
	}{
		{name: "taken at the first attempt"},
		{name: "taken after an attempt failed", fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			deletionWaitsForFinalSnapshot(t, tc.fails)
		})
	}
}

func deletionWaitsForFinalSnapshot(t *testing.T, fails bool) {
	t.Helper()
	f := newBlockFixture(t)
	host := f.cloudHost(firstInstance)
	container := f.containerOn(host)
	grant := f.mustAcquire(host, container)
	f.mounted(host, container, grant)
	if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		return f.storage.DeleteBlockVolume(t.Context(), tx, f.db.volume)
	}); !errors.Is(err, ErrBlockVolumeInUse) {
		t.Fatalf("deleting the volume of a live database = %v, want it refused as in use", err)
	}

	var snapshot uuid.UUID
	err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `update databases set deleted_at = now() where id = $1`, f.db.id); err != nil {
			return err
		}
		var err error
		if snapshot, err = f.storage.RequestBlockVolumeSnapshot(t.Context(), tx, BlockVolumeSnapshotRequest{
			Volume: f.db.volume, Kind: BlockVolumeSnapshotFinal,
		}); err != nil {
			return err
		}
		return f.storage.DeleteBlockVolume(t.Context(), tx, f.db.volume)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.passes()
	if taken := f.ec2.Snapshots(); len(taken) != 0 || f.attachedTo(grant.EC2VolumeID) != firstInstance {
		t.Fatalf("with the engine running EC2 holds snapshots %+v and the volume on %q, want neither touched", taken, f.attachedTo(grant.EC2VolumeID))
	}

	f.release(host, container, grant)
	if fails {
		f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
			return ec2fake.Error(http.StatusBadRequest, "IncorrectState", "refused"), call.Action == "CreateSnapshot"
		}
		f.terminate(host)
		f.ec2.Settle()
		f.passes()
		v := f.volume(f.db.volume)
		if v.Failure == nil || v.Failure.Code != BlockVolumeFinalSnapshotFailed || len(f.ec2.Volumes()) != 1 || len(f.ec2.Snapshots()) != 0 {
			t.Fatalf("with no final snapshot the volume = %+v with failure %+v and EC2 holds %+v, want the volume kept and the failure recorded",
				v, v.Failure, f.ec2.Volumes())
		}
		f.ec2.Refuse = nil
	} else {
		f.passes()
		if taken := f.ec2.Snapshots(); len(taken) != 1 || taken[0].Tags["lazycloud:workspace"] != f.ws.String() {
			t.Fatalf("with the engine stopped EC2 holds snapshots %+v, want one that names its workspace", taken)
		}
	}
	f.passes()
	billingtest.Meter(t, f.pool)
	f.passes()
	if !dbtest.One[bool](t, f.pool, `select exists (select 1 from ledger_entries where source_kind = 'database_volume' and source_id = $1)`, f.db.volume) {
		t.Fatal("deleted database disk missing from usage")
	}
	got, err := f.storage.GetBlockVolumeSnapshot(t.Context(), f.ws, snapshot)
	if err != nil || got.State != BlockVolumeSnapshotReady || got.Volume != nil {
		t.Fatalf("the final snapshot = %+v, %v, want it ready and outliving its volume", got, err)
	}
	if taken, volumes := f.ec2.Snapshots(), f.ec2.Volumes(); len(taken) != 1 || len(volumes) != 0 {
		t.Fatalf("EC2 holds snapshots %+v and volumes %+v, want the snapshot alone", taken, volumes)
	}
}

func TestBlockVolumePassNeedsOneConnection(t *testing.T) {
	t.Parallel()
	f := newBlockFixture(t)
	f.lone = true
	first := f.cloudHost(firstInstance)
	holder := f.containerOn(first)
	held := f.mustAcquire(first, holder)
	f.mounted(first, holder, held)
	var backup uuid.UUID
	err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		var err error
		backup, err = f.storage.RequestBlockVolumeSnapshot(t.Context(), tx, BlockVolumeSnapshotRequest{
			Volume: f.db.volume, Kind: BlockVolumeSnapshotManual,
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.passes()
	if got, err := f.storage.GetBlockVolumeSnapshot(t.Context(), f.ws, backup); err != nil || got.State != BlockVolumeSnapshotReady {
		t.Fatalf("the backup = %+v, %v, want it ready", got, err)
	}
	f.stop(holder, "host_lost")
	f.terminate(first)
	second := f.cloudHost(secondInstance)
	if grant := f.mustAcquire(second, f.containerOn(second)); f.attachedTo(grant.EC2VolumeID) != secondInstance {
		t.Fatalf("the volume is attached to %q, want its new host's instance %s", f.attachedTo(grant.EC2VolumeID), secondInstance)
	}
}

func TestWorkspaceDeletionWaitsForBlockStorage(t *testing.T) {
	t.Parallel()
	f := newBlockFixture(t)
	host := f.cloudHost(firstInstance)
	container := f.containerOn(host)
	grant := f.mustAcquire(host, container)
	f.mounted(host, container, grant)
	err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := f.storage.RequestBlockVolumeSnapshot(t.Context(), tx, BlockVolumeSnapshotRequest{
			Volume: f.db.volume, Kind: BlockVolumeSnapshotManual,
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.passes()

	deleted := func() DeletionProgress {
		t.Helper()
		var progress DeletionProgress
		for range blockRounds {
			var err error
			if progress, err = f.storage.DeleteWorkspaceStorage(t.Context(), f.logger, f.ws); err != nil {
				t.Fatal(err)
			}
			billingtest.Meter(t, f.pool)
			f.pass()
			if _, err := f.storage.Sweep(t.Context(), f.logger); err != nil {
				t.Fatal(err)
			}
		}
		return progress
	}
	f.stop(container, "stopped")
	dbtest.Exec(t, f.pool, `update databases set deleted_at = now() where id = $1`, f.db.id)
	if progress := deleted(); progress != DeletionWaiting {
		t.Fatalf("with its volume on a running host the workspace's storage deletion is %s, want waiting, which the caller does not repeat at once", progress)
	}
	if len(f.ec2.Snapshots()) != 0 || f.attachedTo(grant.EC2VolumeID) != firstInstance {
		t.Fatalf("EC2 holds snapshots %+v and the volume on %q, want the snapshot deleted and the volume kept until its host ends",
			f.ec2.Snapshots(), f.attachedTo(grant.EC2VolumeID))
	}

	f.terminate(host)
	f.ec2.Settle()
	if deleted() != DeletionDone {
		t.Fatalf("the workspace's storage is not deleted with its host ended: %+v", f.volume(f.db.volume))
	}
	if volumes := f.ec2.Volumes(); len(volumes) != 0 {
		t.Fatalf("EC2 still holds %+v", volumes)
	}
}

func TestBlockStorageNoRowReferencesIsReportedAndKept(t *testing.T) {
	t.Parallel()
	f := newBlockFixture(t)
	referenced := f.db
	orphaned := f.database("ledger", BlockVolumeSpec{SizeGiB: 20, IOPS: 3000, Throughput: 125})
	foreign := f.database("archive", BlockVolumeSpec{SizeGiB: 20, IOPS: 3000, Throughput: 125})
	ec2IDs := map[uuid.UUID]string{}
	for n, db := range []blockDatabase{referenced, orphaned, foreign} {
		host := f.hostOf(&db, []string{firstInstance, secondInstance, "i-0000000000000000c"}[n])
		ec2IDs[db.volume] = f.mustAcquire(host, f.containerOf(db, host)).EC2VolumeID
	}
	f.ec2.SetVolume(ec2IDs[orphaned.volume], func(v *ec2fake.Volume) {
		v.Tags["lazycloud:block-volume"] = uuid.NewString()
		v.Attachment, v.State = nil, "available"
	})
	f.ec2.SetVolume(ec2IDs[foreign.volume], func(v *ec2fake.Volume) {
		v.Tags["lazycloud:fleet"] = "another-deployment"
		v.Tags["lazycloud:block-volume"] = uuid.NewString()
	})

	report, err := f.storage.ReportUnknownBlockStorage(t.Context(), f.logger)
	if err != nil {
		t.Fatal(err)
	}
	if report.Volumes != 1 || report.Snapshots != 0 {
		t.Fatalf("the report counts %+v, want the one volume of this fleet no row references", report)
	}
	f.ec2.Settle()
	if volumes := f.ec2.Volumes(); len(volumes) != len(ec2IDs) {
		t.Fatalf("EC2 holds %d volumes after the report, want all %d kept", len(volumes), len(ec2IDs))
	}
}

func TestAReplicaNodeHoldsOnlyItsOwnVolumeAndItsBackupIsItsDatabases(t *testing.T) {
	t.Parallel()
	f := newBlockFixture(t)
	ctx := t.Context()
	replica := f.node("orders_r1", &f.db.id, BlockVolumeSpec{SizeGiB: 20, IOPS: 3000, Throughput: 125})
	host := f.hostOf(&replica, secondInstance)
	container := f.containerOf(replica, host)
	f.mounted(host, container, f.mustAcquire(host, container))
	if own, other := f.volume(replica.volume), f.volume(f.db.volume); own.Holder == nil || *own.Holder != container || other.Holder != nil {
		t.Fatalf("the replica's volume = %+v and the database's = %+v, want the replica's container to hold its own alone", own, other)
	}

	var backup uuid.UUID
	err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		var err error
		backup, err = f.storage.RequestBlockVolumeSnapshot(ctx, tx, BlockVolumeSnapshotRequest{Volume: replica.volume, Kind: BlockVolumeSnapshotManual})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := f.storage.ListBlockVolumeSnapshots(ctx, f.ws, &f.db.id, "", 10)
	if err != nil || len(listed.Snapshots) != 1 {
		t.Fatalf("the database's backups = %+v, %v; want the one taken from its replica's volume", listed.Snapshots, err)
	}
	if got := listed.Snapshots[0]; got.ID != backup || got.Database != f.db.id || got.DatabaseName != "orders" ||
		got.Volume == nil || *got.Volume != replica.volume {
		t.Fatalf("the backup = %+v, want it recorded on the database orders and taken from the replica's volume", got)
	}
}
