package databases_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/databases/databasestest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type node struct {
	f      *fixture
	id     databases.ID
	of     databases.Node
	engine databasestest.Engine
	held   *databases.NodeDirective
	seq    uint64
}

func (f *fixture) nodes(id databases.ID) []databases.Node {
	f.t.Helper()
	nodes, err := f.databases.Nodes(f.t.Context(), f.ws, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return nodes
}

func (f *fixture) run(n databases.Node) *node {
	f.t.Helper()
	engine := f.Run(databases.Database{ID: n.ID, Workload: n.Workload, Volume: n.Volume})
	return &node{f: f, id: n.ID, of: n, engine: engine}
}

func (n *node) send(report databases.NodeReport) (databases.NodeDirective, error) {
	orders, err := n.f.databases.ReportNode(n.f.t.Context(), n.engine.Host, execution.ContainerID(n.engine.Container), report)
	return orders.Directive, err
}

func (n *node) report(role databases.Role, connected, synced bool) databases.NodeDirective {
	n.f.t.Helper()
	n.seq++
	directive, err := n.send(databases.NodeReport{Sequence: n.seq, Held: n.held, Role: &role, PeerConnected: connected, PeerSync: synced})
	if err != nil {
		n.f.t.Fatal(err)
	}
	n.held = &directive
	return directive
}

func (n *node) asPrimary(standbyStreams, standbySynchronous bool) databases.NodeDirective {
	n.f.t.Helper()
	return n.report(databases.RolePrimary, standbyStreams, standbySynchronous)
}

func (n *node) asStandby(streams bool) databases.NodeDirective {
	n.f.t.Helper()
	return n.report(databases.RoleStandby, streams, false)
}

func (n *node) asksToRebuild() databases.NodeOrders {
	n.f.t.Helper()
	n.seq++
	orders, err := n.f.databases.ReportNode(n.f.t.Context(), n.engine.Host, execution.ContainerID(n.engine.Container),
		databases.NodeReport{Sequence: n.seq, Held: n.held, Rebuild: true})
	if err != nil {
		n.f.t.Fatal(err)
	}
	n.held = &orders.Directive
	return orders
}

func (n *node) rebuilds() {
	n.f.t.Helper()
	n.asStandby(true)
	if orders := n.asksToRebuild(); !orders.Rebuild || orders.Directive.Role != databases.RoleStandby {
		n.f.t.Fatalf("a standby that asks to rebuild under the directive it was just given is answered %+v, want that it may", orders)
	}
}

func (n *node) silent() {
	dbtest.Exec(n.f.t, n.f.pool, "update hosts set last_seen_at = now() - interval '1 day' where id = $1", uuid.UUID(n.engine.Host))
}

func (f *fixture) restartedServer() {
	f.t.Helper()
	if err := compute.BeatServer(f.t.Context(), f.pool, uuid.New()); err != nil {
		f.t.Fatal(err)
	}
}

func (n *node) heard() {
	dbtest.Exec(n.f.t, n.f.pool, "update hosts set last_seen_at = now() where id = $1", uuid.UUID(n.engine.Host))
}

type pair struct {
	db               databases.Database
	primary, standby *node
}

func (f *fixture) settle() databases.ClusterPass {
	f.t.Helper()
	pass, err := f.databases.SettleClusters(f.t.Context(), f.logger)
	if err != nil {
		f.t.Fatal(err)
	}
	return pass
}

func (f *fixture) create(engine apitypes.DatabaseEngine, replicas int, zone databases.ReplicaZone) databases.Database {
	f.t.Helper()
	db, err := f.databases.Create(f.t.Context(), f.ws, databases.CreateRequest{
		Name: "orders", Engine: engine, Size: smallest(), Mode: databases.ModeDurable, VolumeGiB: new(int32(20)),
		Replicas: replicas, ReplicaZone: &zone,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return db
}

func (f *fixture) cluster(engine apitypes.DatabaseEngine) pair {
	f.t.Helper()
	db := f.create(engine, 1, databases.ReplicaZoneSame)
	primary := f.run(f.nodes(db.ID)[0])
	f.settle()
	standby := f.run(f.nodes(db.ID)[1])
	primary.asPrimary(false, false)
	standby.asStandby(false)
	return pair{db: db, primary: primary, standby: standby}
}

func (f *fixture) streaming(engine apitypes.DatabaseEngine) pair {
	f.t.Helper()
	p := f.cluster(engine)
	p.standby.asStandby(true)
	p.primary.asPrimary(true, false)
	p.primary.asPrimary(true, engine == apitypes.Postgres)
	return p
}

func (f *fixture) routed(alias string) uuid.UUID {
	f.t.Helper()
	return dbtest.One[uuid.UUID](f.t, f.pool, "select workload_id from pod_addresses where workspace_id = $1 and alias = $2", uuid.UUID(f.ws), alias)
}

func state(db databases.Database) databases.SyncState {
	if db.SyncState == nil {
		return ""
	}
	return *db.SyncState
}

func (f *fixture) workload(id control.WorkloadID) control.WorkloadState {
	f.t.Helper()
	return control.WorkloadState(dbtest.One[string](f.t, f.pool, `select desired_state from workloads where id = $1`, uuid.UUID(id)))
}

func TestAReplicaIsANodeOfItsDatabaseAndNotADatabaseOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	db := f.create(apitypes.Postgres, 1, databases.ReplicaZoneSame)
	f.Run(db)

	nodes := f.nodes(db.ID)
	if len(nodes) != 2 {
		t.Fatalf("the database's nodes = %+v; want the database and its replica", nodes)
	}
	if first := nodes[0]; first.ID != db.ID || first.Role != databases.RolePrimary || first.Workload != db.Workload ||
		first.Status.Phase != databases.PhaseReady || first.Zone == nil || *first.Zone != "us-east-2a" {
		t.Errorf("the first node = %+v, want the database itself, primary and ready in its volume's zone", first)
	}
	node := nodes[1].ID
	if second := nodes[1]; second.ID == db.ID || second.Role != databases.RoleStandby || second.Workload == db.Workload ||
		second.Volume == nil || second.Zone != nil || second.Streaming {
		t.Errorf("the second node = %+v, want the replica, standby, with its own volume, no place yet and not streaming", second)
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
	if got := f.get(db.ID); got.Primary != db.ID || state(got) != databases.SyncSolo || got.Status.Phase != databases.PhaseReady ||
		got.ReadHost == nil || *got.ReadHost != "orders-ro.db.internal" {
		t.Errorf("the database = %+v, want itself primary, committing alone, ready as its primary is, with a read address", got)
	}
	if n := f.count("databases", "workspace_id = $1 and deleted_at is null", uuid.UUID(f.ws)); n != 2 {
		t.Errorf("%d rows remain after the calls on the replica, want the database and its replica untouched", n)
	}
}

func TestAPrimaryRequiresItsStandbyOnlyWhileTheServerSaysSo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.cluster(apitypes.Postgres)
	primary, standby := p.primary, p.standby
	check := func(step string, sync databases.SyncState, epoch int64) {
		t.Helper()
		if got := f.get(p.db.ID); state(got) != sync || got.ClusterEpoch != epoch || got.Primary != p.db.ID {
			t.Fatalf("after %s the database is %s at epoch %d with primary %s; want %s at epoch %d with its own node primary",
				step, state(got), got.ClusterEpoch, got.Primary, sync, epoch)
		}
	}
	if d := primary.asPrimary(false, false); d.Role != databases.RolePrimary || d.Sync || d.PrimaryHost != "orders.db.internal" {
		t.Fatalf("the primary of a new database is directed %+v, want primary and committing alone", d)
	}
	if d := standby.asStandby(true); d.Role != databases.RoleStandby || d.Sync || d.PrimaryHost != "orders.db.internal" {
		t.Fatalf("the replica is directed %+v, want a standby of the database's address", d)
	}
	check("the standby streams", databases.SyncSolo, 0)

	if d := standby.report(databases.RolePrimary, true, true); d.Role != databases.RoleStandby {
		t.Fatalf("a standby that claims to be primary is directed %+v", d)
	}
	check("the standby claims a synchronous peer", databases.SyncSolo, 0)

	if d := primary.asPrimary(true, true); !d.Sync {
		t.Fatalf("the primary whose standby caught up is directed %+v, want it asked to require the standby", d)
	}
	check("the primary claims a synchronous standby before it was asked to require one", databases.SyncSolo, 0)

	stale := *primary.held
	if d := primary.asPrimary(true, true); !d.Sync || d.Epoch != 1 {
		t.Fatalf("the primary that requires its standby is directed %+v, want epoch 1 and still requiring it", d)
	}
	check("the primary reports its standby synchronous", databases.SyncSync, 1)

	role := databases.RolePrimary
	if _, err := primary.send(databases.NodeReport{Sequence: primary.seq - 1, Held: primary.held, Role: &role}); err != nil {
		t.Fatal(err)
	}
	check("a report older than the primary's last says the standby is gone", databases.SyncSync, 1)

	primary.seq++
	if d, err := primary.send(databases.NodeReport{Sequence: primary.seq, Held: &stale, Role: &role}); err != nil || !d.Sync {
		t.Fatalf("a primary holding an old epoch is directed %+v, %v; want it still requiring its standby", d, err)
	}
	check("a primary holding an old epoch says the standby is gone", databases.SyncSync, 1)

	if d := primary.asPrimary(false, false); d.Sync || d.Epoch != 2 {
		t.Fatalf("the primary that lost its standby is directed %+v, want it told to commit alone at epoch 2", d)
	}
	check("the primary reports its standby gone", databases.SyncSolo, 2)
}

func TestADatabaseFailsOverOnlyToAStandbyThatHoldsEveryConfirmedWrite(t *testing.T) {
	t.Parallel()
	stopped := func(p pair) { p.f().StopContainer(p.primary.engine) }
	unreachable := func(p pair) { p.standby.asStandby(false) }
	for _, tc := range []struct {
		name      string
		engine    apitypes.DatabaseEngine
		arrange   func(f *fixture) pair
		fail      func(p pair)
		promoted  bool
		waits     bool
		stillRuns bool
	}{
		{name: "the primary's container stops", engine: apitypes.Postgres, fail: stopped, promoted: true},
		{name: "a Valkey primary's container stops", engine: apitypes.Valkey, fail: stopped, promoted: true},
		{name: "the primary's container stops while it commits alone", engine: apitypes.Postgres,
			arrange: func(f *fixture) pair {
				p := f.cluster(apitypes.Postgres)
				p.standby.asStandby(true)
				return p
			}, fail: stopped},
		{name: "a Valkey primary's container stops before its standby ever connected", engine: apitypes.Valkey,
			arrange: func(f *fixture) pair { return f.cluster(apitypes.Valkey) }, fail: stopped},
		{name: "the primary's container stops after the standby's container was replaced", engine: apitypes.Postgres,
			fail: func(p pair) {
				p.f().End(p.standby.engine)
				p.standby = p.f().run(p.standby.of)
				p.standby.asStandby(false)
				stopped(p)
			}},
		{name: "the primary's container stops after the standby was let rebuild", engine: apitypes.Postgres,
			fail: func(p pair) { p.standby.rebuilds(); p.standby.asStandby(false); stopped(p) }},
		{name: "a Valkey primary's container stops after the standby was let rebuild", engine: apitypes.Valkey,
			fail: func(p pair) { p.standby.rebuilds(); p.standby.asStandby(false); stopped(p) }},
		{name: "the primary's container stops after the standby rebuilt and streams again", engine: apitypes.Postgres,
			fail: func(p pair) { p.standby.rebuilds(); p.standby.asStandby(true); stopped(p) }, promoted: true},
		{name: "the standby cannot reach a primary whose host missed a report", engine: apitypes.Postgres,
			fail: func(p pair) { dbtest.ServingServer(p.f().t, p.f().pool); p.primary.silent(); unreachable(p) }, promoted: true, stillRuns: true},
		{name: "the standby cannot reach a primary whose host missed a report while a restarted server waits for hosts to reconnect",
			engine: apitypes.Postgres, fail: func(p pair) { p.f().restartedServer(); p.primary.silent(); unreachable(p) }, waits: true},
		{name: "the standby cannot reach a primary whose host still reports", engine: apitypes.Postgres,
			fail: func(p pair) { p.primary.heard(); unreachable(p) }, waits: true},
		{name: "the user stops the database", engine: apitypes.Postgres,
			fail: func(p pair) {
				if _, err := p.f().databases.Stop(p.f().t.Context(), p.f().ws, p.db.ID); err != nil {
					p.f().t.Fatal(err)
				}
				stopped(p)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			var p pair
			if tc.arrange != nil {
				p = tc.arrange(f)
			} else {
				p = f.streaming(tc.engine)
			}
			before := f.get(p.db.ID)
			tc.fail(p)
			notified := dbtest.Listen(t, f.pool, databases.Channel)
			pass := f.settle()
			got := f.get(p.db.ID)
			if (pass.Again == nil) == tc.waits {
				t.Errorf("the pass asks to run again at %v, want that only while it waits for the primary's host to miss a report", pass.Again)
			}
			if !tc.promoted {
				if got.Primary != p.primary.id || f.routed("orders") != uuid.UUID(p.primary.of.Workload) {
					t.Fatalf("the database's primary is %s and its address routes to %s, want its primary %s kept",
						got.Primary, f.routed("orders"), p.primary.id)
				}
				return
			}
			if n := notified(); n.Payload != p.db.ID.String() {
				t.Errorf("the failover notified %q, want the database %s", n.Payload, p.db.ID)
			}
			to := uuid.UUID(p.standby.of.Workload)
			if got.Primary != p.standby.id || got.ClusterEpoch != before.ClusterEpoch+1 || got.Workload != p.standby.of.Workload ||
				(tc.engine == apitypes.Postgres && state(got) != databases.SyncSolo) {
				t.Fatalf("after the failover the database is %+v, want the standby %s primary, committing alone, one epoch on", got, p.standby.id)
			}
			if f.routed("orders") != to || f.routed("orders-ro") != to {
				t.Fatalf("the database's address routes to %s and its read address to %s, want both at the promoted node's workload %s",
					f.routed("orders"), f.routed("orders-ro"), to)
			}
			if d := p.standby.asStandby(false); d.Role != databases.RolePrimary || d.Epoch != got.ClusterEpoch || d.Sync {
				t.Fatalf("the promoted node is directed %+v, want primary at the new epoch and committing alone", d)
			}
			if tc.stillRuns {
				if d := p.primary.asPrimary(false, false); d.Role != databases.RoleStandby || d.Epoch != got.ClusterEpoch {
					t.Fatalf("the old primary is directed %+v, want a standby at the new epoch", d)
				}
				if after := f.get(p.db.ID); state(after) != state(got) || after.ClusterEpoch != got.ClusterEpoch || after.Primary != got.Primary {
					t.Fatalf("the old primary's report that its standby is gone left the database %+v, want it unchanged", after)
				}
			}
			if again := f.settle(); again.Settled != 0 {
				t.Fatalf("a second pass settled %d databases, want the failover done once", again.Settled)
			}
		})
	}
}

func (p pair) f() *fixture { return p.primary.f }

func TestAStandbyIsLetRebuildOnlyUnderTheDirectiveOfTheCurrentEpoch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	epoch := f.get(p.db.ID).ClusterEpoch
	if p.standby.held.Epoch == epoch {
		t.Fatalf("the standby holds the directive of epoch %d, want an older one than the database's", epoch)
	}
	if orders := p.standby.asksToRebuild(); orders.Rebuild || orders.Directive.Role != databases.RoleStandby || orders.Directive.Epoch != epoch {
		t.Fatalf("a standby that asks to rebuild under an older epoch is answered %+v, want only the directive of epoch %d", orders, epoch)
	}
	p.standby.asStandby(true)
	f.StopContainer(p.primary.engine)
	f.settle()
	if got := f.get(p.db.ID); got.Primary != p.standby.id {
		t.Fatalf("the database's primary is %s, want the standby %s that still ran on its data promoted", got.Primary, p.standby.id)
	}
	if orders := p.standby.asksToRebuild(); orders.Rebuild || orders.Directive.Role != databases.RolePrimary {
		t.Fatalf("a node that asks to rebuild under the directive it held before its promotion is answered %+v, want only that it is primary", orders)
	}
}

func TestReadsGoToTheStandbyOnlyWhileItStreams(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.cluster(apitypes.Postgres)
	primary, standby := uuid.UUID(p.primary.of.Workload), uuid.UUID(p.standby.of.Workload)
	for _, step := range []struct {
		name string
		do   func()
		want uuid.UUID
	}{
		{name: "before the standby streams", do: func() {}, want: primary},
		{name: "once the standby streams", do: func() { p.standby.asStandby(true) }, want: standby},
		{name: "when the standby reports it no longer streams", do: func() { p.standby.asStandby(false) }, want: primary},
		{name: "when the standby streams again", do: func() { p.standby.asStandby(true) }, want: standby},
		{name: "when the standby's container stops", do: func() { f.StopContainer(p.standby.engine); f.settle() }, want: primary},
	} {
		step.do()
		if got := f.routed("orders-ro"); got != step.want {
			t.Fatalf("%s the read address routes to workload %s, want %s", step.name, got, step.want)
		}
		if got := f.routed("orders"); got != primary {
			t.Fatalf("%s the database's address routes to workload %s, want its primary %s", step.name, got, primary)
		}
	}
	nodes := f.nodes(p.db.ID)
	if nodes[1].Streaming || nodes[0].Streaming {
		t.Fatalf("the nodes are %+v, want neither streaming after the standby's container stopped", nodes)
	}
}

func TestAStandbyLostWhileRequiredLeavesThePrimaryCommittingAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	f.StopContainer(p.standby.engine)
	f.settle()
	if got := f.get(p.db.ID); state(got) != databases.SyncSolo || got.Primary != p.db.ID || got.ClusterEpoch != 2 {
		t.Fatalf("with its standby's container gone the database is %+v, want it committing alone under the same primary", got)
	}
	if d := p.primary.asPrimary(false, false); d.Sync || d.Role != databases.RolePrimary {
		t.Fatalf("the primary is directed %+v, want it told to commit alone", d)
	}
	f.StopContainer(p.primary.engine)
	f.settle()
	if got := f.get(p.db.ID); got.Primary != p.db.ID {
		t.Fatalf("a database committing alone failed over to %s", got.Primary)
	}
}

func TestAReplicaIsAddedAndRemoved(t *testing.T) {
	t.Parallel()
	one, none := 1, 0
	different := databases.ReplicaZoneDifferent
	for _, tc := range []struct {
		name        string
		created     bool
		zone        databases.ReplicaZone
		failover    bool
		earlierSpec bool
	}{
		{name: "created with the database", created: true, zone: databases.ReplicaZoneSame},
		{name: "added to a running database in another zone", zone: databases.ReplicaZoneDifferent},
		{name: "added to a database whose primary was deployed before replicas existed", zone: databases.ReplicaZoneDifferent, earlierSpec: true},
		{name: "removed after it became the primary", created: true, zone: databases.ReplicaZoneSame, failover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := t.Context()
			replicas := 0
			if tc.created {
				replicas = 1
			}
			db := f.create(apitypes.Postgres, replicas, tc.zone)
			if tc.earlierSpec {
				dbtest.Exec(t, f.pool, `
update releases r set spec = jsonb_set(r.spec, '{pod,command}', '["bash", "-c", "exec postgres"]'), spec_digest = sha256('earlier'::bytea)
from workloads w where w.id = $1 and r.id = w.active_release_id`, uuid.UUID(db.Workload))
			}
			release := func() uuid.UUID {
				return dbtest.One[uuid.UUID](t, f.pool, "select active_release_id from workloads where id = $1", uuid.UUID(db.Workload))
			}
			deployed := release()
			alone := holdings{Databases: 1, Volumes: 1, Secrets: 2, Workloads: 1}
			primary := f.run(f.nodes(db.ID)[0])
			if !tc.created {
				if got := f.holdings(); got != alone {
					t.Fatalf("a database with no replica holds %+v, want %+v", got, alone)
				}
				updated, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{Replicas: &one, ReplicaZone: &different})
				if err != nil || updated.Replicas != 1 || updated.ReplicaZone != tc.zone {
					t.Fatalf("adding a replica = %+v, %v", updated, err)
				}
			}
			f.settle()
			nodes := f.nodes(db.ID)
			if got := f.holdings(); len(nodes) != 2 || got != (holdings{Databases: 2, Volumes: 2, Secrets: 3, Workloads: 2}) {
				t.Fatalf("with a replica the database has nodes %+v and holds %+v, want two nodes, two volumes and a read secret", nodes, got)
			}
			replica := nodes[1]
			started := *f.releasedSpec(databases.Database{Workload: replica.Workload}).Pod.Command
			if got := *f.releasedSpec(db).Pod.Command; !slices.Equal(got, started) || (release() != deployed) != tc.earlierSpec {
				t.Fatalf("with a replica the primary starts with %q under a new release %v, want the replica's start command and a new release only when its own was earlier",
					got, release() != deployed)
			}
			if tc.earlierSpec {
				f.End(primary.engine)
				primary = f.run(f.nodes(db.ID)[0])
			}
			var zone, avoid *string
			err := f.pool.QueryRow(ctx, "select zone, avoid_zone from database_places where database_id = $1", uuid.UUID(replica.ID)).Scan(&zone, &avoid)
			if err != nil {
				t.Fatal(err)
			}
			if same := tc.zone == databases.ReplicaZoneSame; same != (zone != nil && *zone == "us-east-2a") || same == (avoid != nil && *avoid == "us-east-2a") {
				t.Fatalf("the replica is placed in zone %v avoiding %v, want the primary's zone for same and any other for different", zone, avoid)
			}
			if got := f.workload(replica.Workload); got != control.WorkloadActive {
				t.Fatalf("the placed replica's workload is %s, want it started", got)
			}
			spec := f.releasedSpec(databases.Database{Workload: replica.Workload})
			if spec.Secrets == nil || !slices.Equal(*spec.Secrets, []string{databases.PasswordSecret("orders")}) {
				t.Fatalf("the replica's pod is given secrets %v, want only the database's password", spec.Secrets)
			}
			urls, err := f.secrets.Resolve(ctx, f.ws, []string{databases.URLSecret("orders"), databases.ReadURLSecret("orders"), databases.PasswordSecret("orders")})
			if err != nil {
				t.Fatal(err)
			}
			if read := urls[databases.ReadURLSecret("orders")]; !strings.Contains(read, "@orders-ro.db.internal:") ||
				!strings.Contains(read, urls[databases.PasswordSecret("orders")]) || !strings.Contains(urls[databases.URLSecret("orders")], "@orders.db.internal:") {
				t.Fatal("the read secret is not the database's password at its read address, or the database's own secret changed")
			}

			standby := f.run(replica)
			kept := primary
			if tc.failover {
				primary.asPrimary(false, false)
				standby.asStandby(true)
				primary.asPrimary(true, false)
				primary.asPrimary(true, true)
				f.StopContainer(primary.engine)
				f.settle()
				if got := f.get(db.ID); got.Primary != replica.ID {
					t.Fatalf("the database's primary is %s, want the replica %s after the failover", got.Primary, replica.ID)
				}
				kept = standby
			}
			if d := kept.report(databases.RolePrimary, false, false); d.Role != databases.RolePrimary || !d.Standby {
				t.Fatalf("the primary of a database with a replica is directed %+v, want it to hold the log its standby needs", d)
			}
			removed, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{Replicas: &none})
			if err != nil {
				t.Fatal(err)
			}
			if removed.Replicas != 0 || removed.ReadHost != nil || removed.Primary != db.ID || removed.Workload != kept.of.Workload ||
				state(removed) != databases.SyncSolo || removed.Status.Phase != databases.PhaseReady {
				t.Fatalf("without its replica the database is %+v, want its own row primary, running what node %s ran, ready and committing alone", removed, kept.id)
			}
			if got := f.holdings(); got != alone || len(f.nodes(db.ID)) != 1 {
				t.Fatalf("without its replica the database holds %+v and has nodes %+v, want %+v and one node", got, f.nodes(db.ID), alone)
			}
			if got := f.routed("orders"); got != uuid.UUID(kept.of.Workload) {
				t.Fatalf("the database's address routes to %s, want the kept node's workload %s", got, uuid.UUID(kept.of.Workload))
			}
			if host := dbtest.One[uuid.UUID](t, f.pool, "select database_id from hosts where id = $1", uuid.UUID(kept.engine.Host)); host != uuid.UUID(db.ID) {
				t.Fatalf("the kept node's host belongs to database row %s, want the database's own %s", host, db.ID)
			}
			if d := kept.report(databases.RolePrimary, false, false); d.Role != databases.RolePrimary || d.Sync || d.Standby {
				t.Fatalf("the kept node is directed %+v, want primary, committing alone and holding no log for a standby", d)
			}
			bigger := largest()
			if resized, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{Size: &bigger}); err != nil || resized.Size != bigger ||
				f.releasedSpec(resized).Pod.Database.Size != bigger || f.holdings() != alone {
				t.Fatalf("resizing the database after its replica went = %+v, %v with holdings %+v; want its one workload at %s", resized, err, f.holdings(), bigger)
			}
			again, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{Replicas: &one})
			if err != nil || again.Replicas != 1 || len(f.nodes(db.ID)) != 2 || f.routed("orders-ro") != uuid.UUID(kept.of.Workload) {
				t.Fatalf("adding a replica again = %+v, %v with nodes %+v", again, err, f.nodes(db.ID))
			}
		})
	}
}

func TestAReplicaNeedsANameItsReadAddressFits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	long := strings.Repeat("a", 61)
	one := 1
	request := databases.CreateRequest{Name: long, Engine: apitypes.Postgres, Size: smallest(), Mode: databases.ModeDurable, Replicas: 1}
	if _, err := f.databases.Create(t.Context(), f.ws, request); !errors.Is(err, databases.ErrNameTooLongForReplica) {
		t.Fatalf("creating a database with a replica under a name its read address cannot hold = %v", err)
	}
	request.Replicas = 0
	db, err := f.databases.Create(t.Context(), f.ws, request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.databases.Update(t.Context(), f.ws, db.ID, databases.UpdateRequest{Replicas: &one}); !errors.Is(err, databases.ErrNameTooLongForReplica) {
		t.Fatalf("adding a replica to that database = %v", err)
	}
	if got := f.holdings(); got != (holdings{Databases: 1, Volumes: 1, Secrets: 2, Workloads: 1}) {
		t.Fatalf("the refused replica left the workspace holding %+v", got)
	}
}

func TestStopStopsEveryNodeAndStartRunsThemAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	states := func() (primary, standby control.WorkloadState) {
		return f.workload(p.primary.of.Workload), f.workload(p.standby.of.Workload)
	}
	stopped, err := f.databases.Stop(t.Context(), f.ws, p.db.ID)
	if err != nil {
		t.Fatal(err)
	}
	if primary, standby := states(); primary != control.WorkloadStopped || standby != control.WorkloadStopped || state(stopped) != databases.SyncSolo {
		t.Fatalf("a stopped database has workloads %s and %s and is %s, want both stopped and the primary committing alone", primary, standby, state(stopped))
	}
	if d := p.primary.asPrimary(false, false); d.Sync {
		t.Fatalf("the stopping primary is directed %+v, want it to wait for no standby", d)
	}
	started, err := f.databases.Start(t.Context(), f.ws, p.db.ID)
	if err != nil {
		t.Fatal(err)
	}
	if primary, standby := states(); primary != control.WorkloadActive || standby != control.WorkloadActive || started.Primary != p.db.ID {
		t.Fatalf("a started database has workloads %s and %s under primary %s, want both running under the same primary", primary, standby, started.Primary)
	}
}

func TestAResizeMovesTheStandbyFirstAndSwitchesOverBeforeThePrimary(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	small, big := p.db.Size, largest()
	sizes := func() (primary, standby string) {
		return f.releasedSpec(databases.Database{Workload: p.primary.of.Workload}).Pod.Database.Size,
			f.releasedSpec(databases.Database{Workload: p.standby.of.Workload}).Pod.Database.Size
	}
	resizing, err := f.databases.Update(t.Context(), f.ws, p.db.ID, databases.UpdateRequest{Size: &big})
	if err != nil {
		t.Fatal(err)
	}
	if primary, standby := sizes(); resizing.Size != big || primary != small || standby != big {
		t.Fatalf("a resize left the database showing %s with its primary at %s and standby at %s; want %s shown, the standby moved first", resizing.Size, primary, standby, big)
	}
	f.settle()
	if primary, _ := sizes(); primary != small {
		t.Fatalf("the primary moved to %s while the standby had not come back at its new size", primary)
	}

	f.End(p.standby.engine)
	p.primary.asPrimary(false, false)
	p.standby = f.run(p.standby.of)
	p.standby.asStandby(true)
	p.primary.asPrimary(true, false)
	p.primary.asPrimary(true, true)
	f.settle()
	if primary, _ := sizes(); primary != big {
		t.Fatalf("with the resized standby required for every commit the primary is still at %s", primary)
	}
	if got := f.get(p.db.ID); got.Primary != p.db.ID {
		t.Fatalf("the database switched to %s before its primary stopped", got.Primary)
	}

	f.StopContainer(p.primary.engine)
	f.settle()
	f.settle()
	got := f.get(p.db.ID)
	if got.Primary != p.standby.id || got.Size != big {
		t.Fatalf("after the primary stopped for its resize the database is %+v, want the resized standby promoted", got)
	}
	if n := f.count("databases", "id = $1 and resize_to is not null", uuid.UUID(p.db.ID)); n != 0 {
		t.Fatal("the resize is still recorded after every node runs the size")
	}
}

func TestEveryNodeGrowsWithItsDatabase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.cluster(apitypes.Postgres)
	grown := int32(40)
	if _, err := f.databases.Update(t.Context(), f.ws, p.db.ID, databases.UpdateRequest{VolumeGiB: &grown}); err != nil {
		t.Fatal(err)
	}
	for _, n := range f.nodes(p.db.ID) {
		if n.Volume == nil || n.Volume.TargetGiB != int(grown) {
			t.Errorf("node %s has volume %+v, want it growing to %d GiB", n.Name, n.Volume, grown)
		}
	}
}

func TestBackupsFollowThePrimaryAndBelongToTheDatabase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	volumeOf := func(n *node) uuid.UUID {
		return dbtest.One[uuid.UUID](t, f.pool, "select block_volume_id from databases where id = $1", uuid.UUID(n.id))
	}
	first := f.backUp(p.db)
	if first.Volume == nil || *first.Volume != volumeOf(p.primary) || first.Database != uuid.UUID(p.db.ID) {
		t.Fatalf("the backup %+v is not of the primary's volume under the database", first)
	}
	f.StopContainer(p.primary.engine)
	f.settle()
	second := f.backUp(p.db)
	if second.Volume == nil || *second.Volume != volumeOf(p.standby) || second.Database != uuid.UUID(p.db.ID) ||
		second.State != storage.BlockVolumeSnapshotReady {
		t.Fatalf("after the failover the backup %+v is not of the promoted node's volume under the database", second)
	}
	if pass := f.takeBackups(); pass.Expired != 1 {
		t.Fatalf("the backup pass expired %d backups, want the old primary's, which the promoted node's replaces", pass.Expired)
	}
	if got := f.backup(first.ID); got.ExpiresAt == nil {
		t.Fatalf("the old primary's backup %+v was kept after a newer backup of the database", got)
	}
	if got := f.backup(second.ID); got.ExpiresAt != nil {
		t.Fatalf("the database's latest backup %+v was expired", got)
	}
}

func TestDeleteRemovesEveryNodeAndBacksUpThePrimary(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	f.StopContainer(p.primary.engine)
	f.settle()
	promoted := dbtest.One[uuid.UUID](t, f.pool, "select block_volume_id from databases where id = $1", uuid.UUID(p.standby.id))
	deleted, err := f.databases.Delete(t.Context(), f.ws, p.db.ID, true)
	if err != nil || deleted.FinalBackup == nil {
		t.Fatalf("delete = %+v, %v; want a final backup", deleted, err)
	}
	if got := f.holdings(); got != (holdings{}) {
		t.Fatalf("the workspace still holds %+v after the delete", got)
	}
	if final := f.backup(*deleted.FinalBackup); final.Volume == nil || *final.Volume != promoted || final.Database != uuid.UUID(p.db.ID) {
		t.Fatalf("the final backup %+v is not of the primary's volume under the database", final)
	}
	if again := f.settle(); again.Settled != 0 {
		t.Fatalf("the pass settled %d deleted databases", again.Settled)
	}
}
