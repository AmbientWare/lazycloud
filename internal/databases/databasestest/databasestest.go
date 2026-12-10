// Package databasestest stands in for the cloud fleet and the hosts that
// run database engines, for tests of the databases owner and its callers.
package databasestest

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// Rounds is how many passes settle anything storage does in these tests.
const Rounds = 12

// BlockVolumes returns the storage configuration of a fleet whose EC2 is
// the returned fake.
func BlockVolumes(t testing.TB) (storage.BlockVolumeConfig, *ec2fake.EC2) {
	t.Helper()
	emulator := ec2fake.NewEmulator(t)
	return storage.BlockVolumeConfig{
		Fleet: "lazycloud-test", Endpoint: emulator.URL(), BlockedGrace: time.Hour, DetachForceAfter: time.Hour,
		AWS: &aws.Config{
			Region:      "us-east-2",
			Credentials: credentials.NewStaticCredentialsProvider("AKIAPLATFORM0000TEST", "platform-secret", ""),
			Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
		},
	}, ec2fake.New(emulator)
}

// Fleet runs engines on hosts of the fake EC2 that Storage was configured
// with by BlockVolumes.
type Fleet struct {
	T       testing.TB
	Pool    *pgxpool.Pool
	Storage *storage.Storage
	EC2     *ec2fake.EC2
}

// Engine is a database's container on its host.
type Engine struct {
	Host      compute.HostID
	Instance  string
	Container uuid.UUID
	Durable   bool
	Epoch     int64
	// Format is whether storage let the host format the volume.
	Format bool
}

// Pass runs storage's block volume pass once and lets EC2 finish what it
// was asked.
func (f *Fleet) Pass() {
	f.T.Helper()
	if _, err := f.Storage.ActuateBlockVolumes(f.T.Context(), f.Pool, slog.New(slog.DiscardHandler)); err != nil {
		f.T.Fatal(err)
	}
	f.EC2.Settle()
}

func (f *Fleet) Passes() {
	f.T.Helper()
	for range Rounds {
		f.Pass()
	}
}

// Run places the database's container and reports it serving.
func (f *Fleet) Run(db databases.Database) Engine {
	f.T.Helper()
	e := f.Place(db)
	f.Serve(e)
	return e
}

// Place puts the database's container on a new host that holds its volume,
// in the zone the database's place allows.
func (f *Fleet) Place(db databases.Database) Engine {
	f.T.Helper()
	e, err := f.TryPlace(db)
	if err != nil {
		f.T.Fatalf("acquire: %v", err)
	}
	return e
}

// TryPlace puts the database's container on a new host and asks storage
// for its volume until the passes settle, and returns why storage still
// refuses it.
func (f *Fleet) TryPlace(db databases.Database) (Engine, error) {
	f.T.Helper()
	e := Engine{Instance: "i-00000000000000" + uuid.NewString()[:3], Durable: db.Volume != nil}
	var host uuid.UUID
	var zone string
	err := f.Pool.QueryRow(f.T.Context(), `
insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, region, availability_zone, instance_id, boot_id, market, database_pool, agent_features)
select $1::text, sha256($1::text::bytea), 'online', 2000, 8::bigint << 30, 'us-east-2',
       coalesce(p.zone, case when p.avoid_zone = 'us-east-2a' then 'us-east-2b' else 'us-east-2a' end),
       $1::text, 'first boot', case when p.spot then 'spot' else 'on_demand' end, true, array[$3::text]
from (select max(zone) as zone, max(avoid_zone) as avoid_zone, coalesce(bool_or(spot), false) as spot from database_places where database_id = $2) p
returning id, availability_zone`,
		e.Instance, uuid.UUID(db.ID), string(compute.AgentDatabaseIdentity)).Scan(&host, &zone)
	if err != nil {
		f.T.Fatal(err)
	}
	e.Host = compute.HostID(host)
	f.EC2.Add(ec2fake.Instance{ID: e.Instance, State: "running", Zone: zone}, host.String())
	e.Container = dbtest.One[uuid.UUID](f.T, f.Pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select a.workspace_id, w.active_release_id, w.id, 'starting', $2, 1, 1000, 1 << 30, now()
from workloads w join apps a on a.id = w.app_id where w.id = $1 returning id`,
		uuid.UUID(db.Workload), host)
	if db.Volume != nil {
		var grant storage.BlockVolumeGrant
		var err error
		for range Rounds {
			if grant, err = f.Storage.AcquireBlockVolume(f.T.Context(), e.Host, e.Container); err == nil {
				break
			}
			if _, busy := errors.AsType[*storage.BlockVolumeBusyError](err); !busy {
				f.T.Fatalf("acquire: %v", err)
			}
			f.Pass()
		}
		if err != nil {
			return e, err
		}
		e.Epoch, e.Format = grant.Epoch, grant.FormatAllowed
	}
	return e, nil
}

// HoldSpotRoom records room held for the engine's container on a new
// serving Spot pool host in its host's zone, as compute's planner does.
func (f *Fleet) HoldSpotRoom(e Engine) {
	f.T.Helper()
	dbtest.Exec(f.T, f.Pool, `
with room as (
    insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, region, availability_zone, instance_id, boot_id, market, database_pool)
    select 'spot-room', sha256('spot-room'), 'online', 2000, 8::bigint << 30, region, availability_zone, 'i-spotroom', 'first boot', 'spot', true
    from hosts where id = $2 returning id)
update containers set spot_host_id = (select id from room) where id = $1`, e.Container, uuid.UUID(e.Host))
}

// Serve reports the engine's volume mounted and its container ready.
func (f *Fleet) Serve(e Engine) {
	f.T.Helper()
	if e.Durable {
		if err := f.Storage.ReportBlockVolumeMounted(f.T.Context(), e.Host, e.Container, e.Epoch); err != nil {
			f.T.Fatal(err)
		}
	}
	dbtest.Exec(f.T, f.Pool, `update containers set state = 'ready', ready_at = now() where id = $1`, e.Container)
}

func (f *Fleet) StopContainer(e Engine) {
	f.T.Helper()
	dbtest.Exec(f.T, f.Pool, `update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1`, e.Container)
}

// Release stops the engine's container and releases its volume, as its
// host does once the container exited and the filesystem is unmounted. The
// host keeps running.
func (f *Fleet) Release(e Engine) {
	f.T.Helper()
	f.StopContainer(e)
	if e.Durable {
		if err := f.Storage.ReleaseBlockVolume(f.T.Context(), e.Host, e.Container, e.Epoch); err != nil {
			f.T.Fatal(err)
		}
	}
	f.Passes()
}

// Drain ends the engine's host the way compute ends one it no longer
// needs: no longer bound to serve, its instance still running.
func (f *Fleet) Drain(e Engine) {
	f.T.Helper()
	dbtest.Exec(f.T, f.Pool, `update hosts set phase = 'terminating' where id = $1`, uuid.UUID(e.Host))
}

// Lose records the engine's host lost and its container stopped by the
// server, without a word from the host.
func (f *Fleet) Lose(e Engine) {
	f.T.Helper()
	dbtest.Exec(f.T, f.Pool, `update containers set state = 'stopped', stop_reason = 'host_lost', stopped_at = now() where id = $1`, e.Container)
	dbtest.Exec(f.T, f.Pool, `update hosts set state = 'lost', phase = 'terminating' where id = $1`, uuid.UUID(e.Host))
}

// Terminate records the engine's host instance terminated, in EC2 and as
// compute sees it.
func (f *Fleet) Terminate(e Engine) {
	f.T.Helper()
	dbtest.Exec(f.T, f.Pool, `update hosts set state = 'retired', phase = 'terminating', instance_terminated_at = now() where id = $1`, uuid.UUID(e.Host))
	f.EC2.Set(e.Instance, func(i *ec2fake.Instance) { i.State = "terminated" })
	f.EC2.Settle()
	f.Passes()
}

// End releases the engine's volume and terminates its host.
func (f *Fleet) End(e Engine) {
	f.T.Helper()
	f.Release(e)
	f.Terminate(e)
}
