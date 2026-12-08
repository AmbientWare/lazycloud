package databases_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
)

func (f *fixture) replica(of databases.Database) dbtest.DatabaseRows {
	f.t.Helper()
	return dbtest.NewDatabase(f.t, f.pool, dbtest.Database{
		Workspace: uuid.UUID(f.ws), Name: of.Name + "_r1", Engine: of.Engine, ReplicaOf: (*uuid.UUID)(&of.ID),
		Volume: &dbtest.BlockVolume{SizeGiB: 20},
	})
}

func (f *fixture) roles(id databases.ID) map[databases.ID]databases.Role {
	f.t.Helper()
	nodes, err := f.databases.Nodes(f.t.Context(), f.ws, id)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[databases.ID]databases.Role{}
	for _, node := range nodes {
		out[node.ID] = node.Role
	}
	return out
}

func TestAReplicaIsANodeOfItsDatabaseAndNotADatabaseOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	db := f.postgres()
	f.Run(db)
	replica := f.replica(db)
	node := databases.ID(replica.ID)

	nodes, err := f.databases.Nodes(ctx, f.ws, db.ID)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("the database's nodes = %+v, %v; want the database and its replica", nodes, err)
	}
	if first := nodes[0]; first.ID != db.ID || first.Role != databases.RolePrimary || first.Workload != db.Workload ||
		first.Status.Phase != databases.PhaseReady || first.Zone == nil || *first.Zone != "us-east-2a" {
		t.Errorf("the first node = %+v, want the database itself, primary and ready in its volume's zone", first)
	}
	if second := nodes[1]; second.ID != node || second.Role != databases.RoleStandby || uuid.UUID(second.Workload) != replica.Workload ||
		second.Name != "orders_r1" || second.Volume == nil || second.Zone != nil {
		t.Errorf("the second node = %+v, want the replica, standby, with its own volume and no place yet", second)
	}

	size := largest()
	for name, call := range map[string]func() error{
		"get":   func() error { _, err := f.databases.Get(ctx, f.ws, node); return err },
		"nodes": func() error { _, err := f.databases.Nodes(ctx, f.ws, node); return err },
		"update": func() error {
			_, err := f.databases.Update(ctx, f.ws, node, databases.UpdateRequest{Size: &size})
			return err
		},
		"start":  func() error { _, err := f.databases.Start(ctx, f.ws, node); return err },
		"stop":   func() error { _, err := f.databases.Stop(ctx, f.ws, node); return err },
		"delete": func() error { _, err := f.databases.Delete(ctx, f.ws, node, false); return err },
		"backup": func() error { _, err := f.databases.CreateBackup(ctx, f.ws, node); return err },
		"logs":   func() error { _, err := f.databases.LogSource(ctx, f.ws, node); return err },
	} {
		if err := call(); apitypes.CodeOf(err) != apitypes.NotFound {
			t.Errorf("%s of the replica as a database = %v, want not found", name, err)
		}
	}
	listed, err := f.databases.List(ctx, f.ws, nil, "", 100)
	if err != nil || len(listed.Databases) != 1 || listed.Databases[0].ID != db.ID {
		t.Fatalf("the workspace lists %+v, %v; want only the database", listed.Databases, err)
	}
	if got := f.get(db.ID); got.Primary != db.ID || got.SyncState == nil || *got.SyncState != databases.SyncSolo || got.Status.Phase != databases.PhaseReady {
		t.Errorf("the database = %+v, want itself primary, committing alone and ready", got)
	}
	if n := f.count("databases", "workspace_id = $1 and deleted_at is null", uuid.UUID(f.ws)); n != 2 {
		t.Errorf("%d rows remain after the calls on the replica, want the database and its replica untouched", n)
	}
}

func TestOnlyTheCurrentPrimaryChangesItsCluster(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	db := f.postgres()
	replica := f.replica(db)
	other, err := f.databases.Create(ctx, f.ws, databases.CreateRequest{Name: "billing", Engine: apitypes.Valkey, Size: smallest(), Mode: databases.ModeCache})
	if err != nil {
		t.Fatal(err)
	}
	q := databases.New(f.pool)
	root, node := uuid.UUID(db.ID), replica.ID

	type change func() (int64, error)
	sync := func(by uuid.UUID, state databases.SyncState) change {
		return func() (int64, error) {
			return q.SetSyncState(ctx, databases.SetSyncStateParams{ID: root, PrimaryID: by, SyncState: string(state)})
		}
	}
	promote := func(from, to uuid.UUID) change {
		return func() (int64, error) {
			return q.SetPrimary(ctx, databases.SetPrimaryParams{ID: root, FromPrimaryID: from, PrimaryID: to})
		}
	}
	for _, c := range []struct {
		name    string
		change  change
		refused bool
		epoch   int64
		primary uuid.UUID
		state   databases.SyncState
	}{
		{name: "the standby declares the cluster synchronous", change: sync(node, databases.SyncSync), refused: true, primary: root, state: databases.SyncSolo},
		{name: "the primary declares the cluster synchronous", change: sync(root, databases.SyncSync), epoch: 1, primary: root, state: databases.SyncSync},
		{name: "a node of another database is promoted", change: promote(root, uuid.UUID(other.ID)), refused: true, epoch: 1, primary: root, state: databases.SyncSync},
		{name: "the standby is promoted", change: promote(root, node), epoch: 2, primary: node, state: databases.SyncSolo},
		{name: "the standby is promoted again from the old primary", change: promote(root, node), refused: true, epoch: 2, primary: node, state: databases.SyncSolo},
		{name: "the old primary goes back to committing alone", change: sync(root, databases.SyncSync), refused: true, epoch: 2, primary: node, state: databases.SyncSolo},
	} {
		epoch, err := c.change()
		if c.refused != errors.Is(err, pgx.ErrNoRows) || (!c.refused && (err != nil || epoch != c.epoch)) {
			t.Fatalf("%s = epoch %d, %v; want refused %v, epoch %d", c.name, epoch, err, c.refused, c.epoch)
		}
		got := f.get(db.ID)
		if got.ClusterEpoch != c.epoch || uuid.UUID(got.Primary) != c.primary || got.SyncState == nil || *got.SyncState != c.state {
			t.Fatalf("after %s the database is at epoch %d with primary %s and sync state %v; want epoch %d, primary %s, %s",
				c.name, got.ClusterEpoch, got.Primary, got.SyncState, c.epoch, c.primary, c.state)
		}
	}
	if got := f.roles(db.ID); got[db.ID] != databases.RoleStandby || got[databases.ID(node)] != databases.RolePrimary {
		t.Errorf("the nodes' roles = %v after the promotion, want the replica primary and the database's own node standby", got)
	}
	primary, err := q.DatabasePrimary(ctx, root)
	if err != nil || primary.ID != node || primary.WorkloadID != replica.Workload {
		t.Errorf("the database's primary = %+v, %v; want the promoted replica and its workload", primary, err)
	}
	if got := f.get(other.ID); got.SyncState != nil || got.Primary != other.ID {
		t.Errorf("a Valkey database = primary %s, sync state %v; want itself and no sync state", got.Primary, got.SyncState)
	}
}

func TestADatabaseKeepsItsNameAndAddressWhateverWorkloadServesIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	routed := func() (workload uuid.UUID, index int32) {
		t.Helper()
		err := f.pool.QueryRow(t.Context(), "select workload_id, index from pod_addresses where workspace_id = $1 and alias = 'orders'",
			uuid.UUID(f.ws)).Scan(&workload, &index)
		if err != nil {
			t.Fatal(err)
		}
		return workload, index
	}
	first := f.postgres()
	workload, index := routed()
	if first.Host != "orders.db.internal" || workload != uuid.UUID(first.Workload) {
		t.Fatalf("the database at %s routes to workload %s, want its own %s at orders.db.internal", first.Host, workload, uuid.UUID(first.Workload))
	}
	if n := f.count("pod_addresses", "workspace_id = $1", uuid.UUID(f.ws)); n != 1 {
		t.Fatalf("the workspace holds %d addresses, want only the database's name and none for its pod", n)
	}

	if _, err := f.databases.Delete(t.Context(), f.ws, first.ID, false); err != nil {
		t.Fatal(err)
	}
	second := f.postgres()
	if workload, again := routed(); workload != uuid.UUID(second.Workload) || again != index || second.Workload == first.Workload {
		t.Fatalf("a database made after a deleted one of its name routes to workload %s at address %d, want its own %s at address %d",
			workload, again, uuid.UUID(second.Workload), index)
	}
}
