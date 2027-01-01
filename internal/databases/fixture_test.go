package databases_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/databases/databasestest"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type fixture struct {
	*databasestest.Fleet
	t         *testing.T
	pool      *pgxpool.Pool
	ws        identity.WorkspaceID
	storage   *storage.Storage
	secrets   *secrets.Secrets
	databases *databases.Databases
	execution *execution.Execution
	compute   *compute.Compute
	tcp       *edge.TCPAddress
	ec2       *ec2fake.EC2
	logger    *slog.Logger
}

type option func(*storage.Config, *databases.Config)

func withoutFleet(store *storage.Config, _ *databases.Config) {
	store.BlockVolumes = storage.BlockVolumeConfig{}
}

func withoutTCPEdge(_ *storage.Config, config *databases.Config) { config.Public = nil }

func newFixture(t *testing.T, options ...option) *fixture {
	t.Helper()
	f := &fixture{t: t, pool: dbtest.New(t), logger: slog.New(slog.DiscardHandler)}
	store := storage.Config{}
	store.BlockVolumes, f.ec2 = databasestest.BlockVolumes(t)
	config := databases.DefaultConfig()
	config.Images = databases.WithOlderImages()
	tcp, err := edge.ParseTCPAddress("tls://tcp.lazycloud.test:1995")
	if err != nil {
		t.Fatal(err)
	}
	config.Public = &tcp
	for _, o := range options {
		o(&store, &config)
	}
	exec := execution.NewExecution(f.pool)
	f.execution, f.tcp = exec, config.Public
	comp := compute.NewCompute(f.pool, exec, compute.Config{Fleet: databasestest.ComputeFleet()})
	f.compute = comp
	f.storage = storage.NewStorage(f.pool, store, comp)
	f.Fleet = &databasestest.Fleet{T: t, Pool: f.pool, Storage: f.storage, EC2: f.ec2}
	f.secrets = secretstest.New(t, f.pool)
	f.databases = databases.NewDatabases(f.pool, f.storage, comp, exec, f.secrets, config)
	f.ws = identity.WorkspaceID(dbtest.NewWorkspace(t, f.pool, "acme"))
	dbtest.OwnWorkspaces(t, f.pool)
	return f
}

func smallest() string { return billing.DatabaseSizes()[0].Name }

func largest() string {
	sizes := billing.DatabaseSizes()
	return sizes[len(sizes)-1].Name
}

func (f *fixture) create(engine apitypes.DatabaseEngine, ha bool) databases.Database {
	f.t.Helper()
	db, err := f.databases.Create(f.t.Context(), f.ws, databases.CreateRequest{
		Name: "orders", Engine: engine, Size: smallest(), Mode: databases.ModeDurable, VolumeGiB: new(int32(20)),
		HighAvailability: ha,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return db
}

func (f *fixture) postgres() databases.Database {
	f.t.Helper()
	return f.create(apitypes.Postgres, false)
}

func (f *fixture) update(id databases.ID, req databases.UpdateRequest) databases.Database {
	f.t.Helper()
	db, err := f.databases.Update(f.t.Context(), f.ws, id, req)
	if err != nil {
		f.t.Fatal(err)
	}
	return db
}

func (f *fixture) get(id databases.ID) databases.Database {
	f.t.Helper()
	db, err := f.databases.Get(f.t.Context(), f.ws, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return db
}

func retryBackupsAtOnce(_ *storage.Config, config *databases.Config) { config.BackupRetry = 0 }

func (f *fixture) connect() {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, `
with conn as (insert into cloud_connections (account_id, aws_account_id, phase)
              select user_id, '123456789012', 'ready' from workspace_members where workspace_id = $1 and role = 'owner' returning id),
     moved as (update workspaces set connection_id = (select id from conn) where id = $1),
     backups as (update block_volume_snapshots set connection_id = (select id from conn) where workspace_id = $1)
update block_volumes set connection_id = (select id from conn) where workspace_id = $1`, uuid.UUID(f.ws))
}

func (f *fixture) cannotPay() {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, `update billing_accounts set complimentary_since = null`)
}

func (f *fixture) refuseSnapshots(code string) {
	f.ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
		return ec2fake.Error(http.StatusBadRequest, code, "refused"), call.Action == "CreateSnapshot"
	}
}

func (f *fixture) count(table, where string, args ...any) int {
	f.t.Helper()
	return dbtest.One[int](f.t, f.pool, "select count(*)::int from "+table+" where "+where, args...)
}

func (f *fixture) secretValues(names ...string) map[string]string {
	f.t.Helper()
	values, err := f.secrets.Resolve(f.t.Context(), f.ws, names)
	if err != nil {
		f.t.Fatal(err)
	}
	return values
}

func (f *fixture) workload(id control.WorkloadID) control.WorkloadState {
	f.t.Helper()
	return control.WorkloadState(dbtest.One[string](f.t, f.pool, `select desired_state from workloads where id = $1`, uuid.UUID(id)))
}

func (f *fixture) releasedSpec(id control.WorkloadID) apitypes.WorkloadSpec {
	f.t.Helper()
	raw := dbtest.One[[]byte](f.t, f.pool, `
select r.spec from workloads w join releases r on r.id = w.active_release_id where w.id = $1`, uuid.UUID(id))
	var spec apitypes.WorkloadSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		f.t.Fatal(err)
	}
	return spec
}
