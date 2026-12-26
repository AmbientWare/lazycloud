package databases_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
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
	last   databases.NodeReport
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

func (n *node) send(report databases.NodeReport) (databases.NodeOrders, error) {
	return n.f.databases.ReportNode(n.f.t.Context(), n.engine.Host, execution.ContainerID(n.engine.Container), report)
}

func (n *node) next(report databases.NodeReport) databases.NodeOrders {
	n.f.t.Helper()
	n.seq++
	report.Sequence, report.Held = n.seq, n.held
	orders, err := n.send(report)
	if err != nil {
		n.f.t.Fatal(err)
	}
	n.held = &orders.Directive
	return orders
}

func (n *node) report(role databases.Role, connected, synced bool) databases.NodeDirective {
	n.f.t.Helper()
	n.last = databases.NodeReport{Role: &role, PeerConnected: connected, PeerSync: synced,
		CredentialsApplied: n.last.CredentialsApplied, CredentialsFailed: n.last.CredentialsFailed}
	return n.next(n.last).Directive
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
	return n.next(databases.NodeReport{Rebuild: true})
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
	dbtest.Exec(n.f.t, n.f.pool, "update hosts set last_seen_at = now() + interval '1 hour' where id = $1", uuid.UUID(n.engine.Host))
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

func (f *fixture) cluster(engine apitypes.DatabaseEngine) pair {
	f.t.Helper()
	db := f.create(engine, true)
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

func (f *fixture) mayRunOnSpot(n *node) bool {
	f.t.Helper()
	return dbtest.One[bool](f.t, f.pool, "select spot from database_places where database_id = $1", uuid.UUID(n.id))
}

func (f *fixture) containerState(n *node) string {
	f.t.Helper()
	return dbtest.One[string](f.t, f.pool, "select state from containers where id = $1", n.engine.Container)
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

func TestAStandbyIsANodeOfItsDatabaseAndNotADatabaseOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	db := f.create(apitypes.Postgres, true)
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
	if got := f.get(db.ID); got.Primary != db.ID || state(got) != databases.SyncSolo || got.Status.Phase != databases.PhaseReady || !got.HighAvailability {
		t.Errorf("the database = %+v, want itself primary, committing alone, ready as its primary is, with a replica", got)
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
	if d, err := primary.send(databases.NodeReport{Sequence: primary.seq, Held: &stale, Role: &role}); err != nil || !d.Directive.Sync {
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
	inPrimarysZone := func(p pair) {
		dbtest.Exec(p.f().t, p.f().pool, `update block_volumes set zone = 'us-east-2a' where id = (select block_volume_id from databases where id = $1)`,
			uuid.UUID(p.standby.id))
	}
	for _, tc := range []struct {
		name      string
		engine    apitypes.DatabaseEngine
		arrange   func(f *fixture) pair
		fail      func(p pair)
		promoted  bool
		waits     bool
		stillRuns bool
		replaced  bool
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
		{name: "a standby in its primary's zone cannot reach a primary whose host missed a report", engine: apitypes.Postgres,
			fail: func(p pair) {
				inPrimarysZone(p)
				dbtest.ServingServer(p.f().t, p.f().pool)
				p.primary.silent()
				unreachable(p)
			}, promoted: true, stillRuns: true, replaced: true},
		{name: "a standby in its primary's zone cannot reach a primary whose host still reports", engine: apitypes.Postgres,
			fail: func(p pair) { inPrimarysZone(p); p.primary.heard(); unreachable(p) }, waits: true},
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
			if nodes := f.nodes(p.db.ID); len(nodes) != 2 || nodes[1].ID != p.standby.id && nodes[0].ID != p.standby.id {
				t.Fatalf("the database's nodes are %+v, want its standby %s kept", nodes, p.standby.id)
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
			billsAs := func(workload control.WorkloadID) []string {
				return dbtest.One[[]string](t, f.pool,
					"select coalesce(array_agg(distinct rate_class), '{}') from containers where workload_id = $1 and state <> 'stopped'", uuid.UUID(workload))
			}
			if got := billsAs(p.standby.of.Workload); !slices.Equal(got, []string{string(billing.DatabaseClass(false))}) {
				t.Errorf("the promoted node's container bills as %v, want as a primary", got)
			}
			if got := billsAs(p.primary.of.Workload); slices.Contains(got, string(billing.DatabaseClass(false))) {
				t.Errorf("the old primary's container bills as %v, want none left billing as a primary", got)
			}
			if tc.stillRuns {
				if d := p.primary.asPrimary(false, false); d.Role != databases.RoleStandby || d.Epoch != got.ClusterEpoch {
					t.Fatalf("the old primary is directed %+v, want a standby at the new epoch", d)
				}
				if after := f.get(p.db.ID); state(after) != state(got) || after.ClusterEpoch != got.ClusterEpoch || after.Primary != got.Primary {
					t.Fatalf("the old primary's report that its standby is gone left the database %+v, want it unchanged", after)
				}
			}
			if again := f.settle(); again.Settled != 0 != tc.replaced {
				t.Fatalf("a second pass settled %d databases, want the failover done once", again.Settled)
			}
			if nodes := f.nodes(p.db.ID); tc.replaced == slices.ContainsFunc(nodes, func(n databases.Node) bool { return n.Workload == p.primary.of.Workload }) {
				t.Fatalf("after the second pass the nodes are %+v, want the old primary's workload %s replaced only when it shares the new one's zone", nodes, uuid.UUID(p.primary.of.Workload))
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

func TestHighAvailabilityTurnsOnAndOff(t *testing.T) {
	t.Parallel()
	on, off := true, false
	for _, tc := range []struct {
		name        string
		created     bool
		failover    bool
		earlierSpec bool
	}{
		{name: "created with the database", created: true},
		{name: "added to a running database"},
		{name: "added to a database whose primary was deployed before replicas existed", earlierSpec: true},
		{name: "removed after it became the primary", created: true, failover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := t.Context()
			db := f.create(apitypes.Postgres, tc.created)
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
				updated, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{HighAvailability: &on})
				if err != nil || !updated.HighAvailability {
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
			if zone != nil || avoid == nil || *avoid != "us-east-2a" {
				t.Fatalf("the replica is placed in zone %v avoiding %v, want any zone but the primary's", zone, avoid)
			}
			if got := f.workload(replica.Workload); got != control.WorkloadActive {
				t.Fatalf("the placed replica's workload is %s, want it started", got)
			}
			names := databases.SecretsOf("orders", databases.DefaultCredential)
			urls, err := f.secrets.Resolve(ctx, f.ws, []string{names.URL, names.ReadURL, *names.Password})
			if err != nil {
				t.Fatal(err)
			}
			if read := urls[names.ReadURL]; !strings.Contains(read, "@orders-ro.db.internal:") ||
				!strings.Contains(read, urls[*names.Password]) || !strings.Contains(urls[names.URL], "@orders.db.internal:") {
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
			removed, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{HighAvailability: &off})
			if err != nil {
				t.Fatal(err)
			}
			if removed.HighAvailability || removed.Primary != db.ID || removed.Workload != kept.of.Workload ||
				state(removed) != databases.SyncSolo || (removed.Status.Phase == databases.PhaseReady) == tc.failover {
				t.Fatalf("without its replica the database is %+v, want its own row primary, running what node %s ran and committing alone, ready unless it leaves Spot", removed, kept.id)
			}
			if got := f.holdings(); got != alone || len(f.nodes(db.ID)) != 1 {
				t.Fatalf("without its replica the database holds %+v and has nodes %+v, want %+v and one node", got, f.nodes(db.ID), alone)
			}
			if got := f.routed("orders"); got != uuid.UUID(kept.of.Workload) {
				t.Fatalf("the database's address routes to %s, want the kept node's workload %s", got, uuid.UUID(kept.of.Workload))
			}
			if d := kept.report(databases.RolePrimary, false, false); d.Role != databases.RolePrimary || d.Sync || d.Standby {
				t.Fatalf("the kept node is directed %+v, want primary, committing alone and holding no log for a standby", d)
			}
			bigger := largest()
			if resized, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{Size: &bigger}); err != nil || resized.Size != bigger ||
				f.releasedSpec(resized).Pod.Database.Size != bigger || f.holdings() != alone {
				t.Fatalf("resizing the database after its replica went = %+v, %v with holdings %+v; want its one workload at %s", resized, err, f.holdings(), bigger)
			}
			again, err := f.databases.Update(ctx, f.ws, db.ID, databases.UpdateRequest{HighAvailability: &on})
			if err != nil || !again.HighAvailability || len(f.nodes(db.ID)) != 2 || f.routed("orders-ro") != uuid.UUID(kept.of.Workload) {
				t.Fatalf("adding a replica again = %+v, %v with nodes %+v", again, err, f.nodes(db.ID))
			}
		})
	}
}

func TestHighAvailabilityNeedsANameItsReadAddressFits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	long := strings.Repeat("a", 61)
	on := true
	request := databases.CreateRequest{Name: long, Engine: apitypes.Postgres, Size: smallest(), Mode: databases.ModeDurable, HighAvailability: true}
	if _, err := f.databases.Create(t.Context(), f.ws, request); !errors.Is(err, databases.ErrNameTooLongForStandby) {
		t.Fatalf("creating a database with a replica under a name its read address cannot hold = %v", err)
	}
	request.HighAvailability = false
	db, err := f.databases.Create(t.Context(), f.ws, request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.databases.Update(t.Context(), f.ws, db.ID, databases.UpdateRequest{HighAvailability: &on}); !errors.Is(err, databases.ErrNameTooLongForStandby) {
		t.Fatalf("adding a replica to that database = %v", err)
	}
	if got := f.holdings(); got != (holdings{Databases: 1, Volumes: 1, Secrets: 2, Workloads: 1}) {
		t.Fatalf("the refused replica left the workspace holding %+v", got)
	}
}

func TestAStandbyInItsPrimarysZoneIsReplacedByOneInAnother(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.streaming(apitypes.Postgres)
	dbtest.Exec(t, f.pool, `update block_volumes set zone = 'us-east-2a' where id = (select block_volume_id from databases where id = $1)`, uuid.UUID(p.standby.id))
	f.settle()
	nodes := f.nodes(p.db.ID)
	if len(nodes) != 2 || nodes[0].ID != p.db.ID || nodes[1].ID == p.standby.id || nodes[1].Zone != nil {
		t.Fatalf("after the pass the database has nodes %+v, want its primary and a new standby with no place yet", nodes)
	}
	if got := f.holdings(); got != (holdings{Databases: 2, Volumes: 2, Secrets: 3, Workloads: 2}) {
		t.Fatalf("after the replacement the workspace holds %+v, want one database with two nodes", got)
	}
	if got := f.get(p.db.ID); !got.HighAvailability || state(got) != databases.SyncSolo || f.routed("orders-ro") != uuid.UUID(p.db.Workload) {
		t.Fatalf("while the new standby copies the primary the database is %+v, want it committing alone with reads on the primary", got)
	}
	standby := f.run(nodes[1])
	if zone := *f.nodes(p.db.ID)[1].Zone; zone == "us-east-2a" {
		t.Fatalf("the new standby runs in %s, the primary's zone", zone)
	}
	standby.asStandby(true)
	if f.settle(); len(f.nodes(p.db.ID)) != 2 || f.nodes(p.db.ID)[1].ID != nodes[1].ID {
		t.Fatalf("a standby in another zone was replaced: nodes %+v", f.nodes(p.db.ID))
	}
}

func TestAPrimaryAFailoverLeftOnSpotMovesToOnDemand(t *testing.T) {
	t.Parallel()
	promotedOnSpot := func(t *testing.T) (*fixture, pair) {
		t.Helper()
		f := newFixture(t)
		p := f.streaming(apitypes.Postgres)
		dbtest.Exec(t, f.pool, "update hosts set market = 'spot' where id = $1", uuid.UUID(p.standby.engine.Host))
		f.StopContainer(p.primary.engine)
		f.settle()
		if got := f.get(p.db.ID); got.Primary != p.standby.id {
			t.Fatalf("after its primary stopped the database's primary is %s, want its standby %s", got.Primary, p.standby.id)
		}
		return f, p
	}
	container := (*fixture).containerState

	t.Run("it hands over to its standby once that one holds every commit", func(t *testing.T) {
		t.Parallel()
		f, p := promotedOnSpot(t)
		promoted := p.standby
		f.End(p.primary.engine)
		promoted.asPrimary(false, false)
		back := f.run(p.primary.of)
		back.asStandby(true)
		promoted.asPrimary(true, false)
		if f.settle(); container(f, promoted) != "ready" {
			t.Fatalf("the primary's container is %s while its standby is not yet required for every commit, want it ready", container(f, promoted))
		}
		promoted.asPrimary(true, true)
		f.settle()
		if got := f.get(p.db.ID); container(f, promoted) != "draining" || got.Primary != promoted.id {
			t.Fatalf("with its standby holding every commit the primary's container is %s under primary %s, want it draining and still primary",
				container(f, promoted), got.Primary)
		}
		f.StopContainer(promoted.engine)
		f.settle()
		if got := f.get(p.db.ID); got.Primary != back.id {
			t.Fatalf("after the Spot node stopped the database's primary is %s, want the node on demand %s", got.Primary, back.id)
		}
		if again := f.settle(); again.Settled != 0 || container(f, back) != "ready" {
			t.Fatalf("a later pass settled %d databases and left the primary's container %s, want the primary kept on demand", again.Settled, container(f, back))
		}
	})

	t.Run("its container is replaced when its standby is removed", func(t *testing.T) {
		t.Parallel()
		f, p := promotedOnSpot(t)
		off := false
		if _, err := f.databases.Update(t.Context(), f.ws, p.db.ID, databases.UpdateRequest{HighAvailability: &off}); err != nil {
			t.Fatal(err)
		}
		if got := container(f, p.standby); got != "draining" {
			t.Fatalf("with no standby to hand over to the Spot primary's container is %s, want it draining for one placed on demand", got)
		}
	})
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

func TestAResizeMovesTheStandbyFirstAndSwitchesOverOnceOntoANodeOnDemand(t *testing.T) {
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
	if f.mayRunOnSpot(p.standby) {
		t.Fatal("the standby the resize promotes may run on Spot, want it placed on demand so the database switches over once")
	}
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
	f.HoldSpotRoom(p.standby.engine)
	f.settle()
	if f.settle(); f.containerState(p.standby) != "ready" {
		t.Fatalf("the standby's container is %s while the primary still runs its old size, want it ready to be promoted", f.containerState(p.standby))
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
	f.End(p.primary.engine)
	p.standby.asPrimary(false, false)
	back := f.run(p.primary.of)
	back.asStandby(true)
	p.standby.asPrimary(true, false)
	p.standby.asPrimary(true, true)
	if again := f.settle(); again.Settled != 0 || f.containerState(p.standby) != "ready" || f.get(p.db.ID).Primary != p.standby.id {
		t.Fatalf("with both nodes at the size a later pass settled %d databases and left the promoted node's container %s under primary %s, want no second switchover",
			again.Settled, f.containerState(p.standby), f.get(p.db.ID).Primary)
	}
	if !f.mayRunOnSpot(back) {
		t.Fatal("the node that came back as the standby may not run on Spot")
	}
}

func TestAStandbyOnDemandGoesBackToSpotOnlyOnceRoomIsHeldAndItHoldsEveryCommitOfAPrimaryThatServes(t *testing.T) {
	t.Parallel()
	held := func(t *testing.T) (*fixture, pair) {
		f := newFixture(t)
		p := f.cluster(apitypes.Postgres)
		dbtest.Exec(t, f.pool, "update hosts set market = 'on_demand' where id = $1", uuid.UUID(p.standby.engine.Host))
		p.standby.asStandby(true)
		p.primary.asPrimary(true, false)
		if again := f.settle(); again.Settled != 0 {
			t.Fatalf("a pass settled %d databases while no Spot host holds room for the standby, want it left on demand", again.Settled)
		}
		f.HoldSpotRoom(p.standby.engine)
		if f.settle(); f.containerState(p.standby) != "ready" {
			t.Fatalf("the standby's container is %s while it is not yet required for every commit, want it ready", f.containerState(p.standby))
		}
		p.primary.asPrimary(true, true)
		return f, p
	}
	t.Run("it moves while the primary serves", func(t *testing.T) {
		t.Parallel()
		f, p := held(t)
		f.settle()
		if got := f.get(p.db.ID); f.containerState(p.standby) != "draining" || f.containerState(p.primary) != "ready" || got.Primary != p.db.ID {
			t.Fatalf("with room held on Spot the standby's container is %s and the primary's %s under primary %s, want only the standby replaced",
				f.containerState(p.standby), f.containerState(p.primary), got.Primary)
		}
	})
	t.Run("it stays while the primary drains", func(t *testing.T) {
		t.Parallel()
		f, p := held(t)
		dbtest.Exec(t, f.pool, "update containers set state = 'draining' where id = $1", p.primary.engine.Container)
		if f.settle(); f.containerState(p.standby) != "ready" {
			t.Fatalf("the standby's container is %s while the primary's drains, want it ready so the database keeps a node that serves", f.containerState(p.standby))
		}
	})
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

func (n *node) fills(usedBytes, totalBytes int64) {
	n.f.t.Helper()
	n.last.VolumeUsedBytes, n.last.VolumeTotalBytes = usedBytes, totalBytes
	n.next(n.last)
}

func (f *fixture) growFullVolumes() int {
	f.t.Helper()
	pass, err := f.databases.GrowFullVolumes(f.t.Context(), f.logger)
	if err != nil {
		f.t.Fatal(err)
	}
	return pass.Requested
}

func TestAVolumeWithALimitGrowsAStepWhenANodeReportsItFull(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rule := databases.DefaultConfig().AutoGrow
	p := f.streaming(apitypes.Postgres)
	size := int32(p.db.Volume.TargetGiB)
	step := max(rule.StepMinGiB, (size*rule.StepPercent+99)/100)
	limit := size + step + 1
	total := int64(size) << 30
	full := total * int64(rule.AtPercent) / 100
	update := func(req databases.UpdateRequest) error {
		_, err := f.databases.Update(t.Context(), f.ws, p.db.ID, req)
		return err
	}
	target := func() int32 {
		t.Helper()
		nodes := f.nodes(p.db.ID)
		for _, n := range nodes {
			if n.Volume.TargetGiB != nodes[0].Volume.TargetGiB {
				t.Fatalf("the nodes' volumes grow to %d and %d GiB, want one size", nodes[0].Volume.TargetGiB, n.Volume.TargetGiB)
			}
		}
		return int32(nodes[0].Volume.TargetGiB)
	}
	waited := func() {
		dbtest.Exec(t, f.pool, "update databases set volume_grown_at = volume_grown_at - make_interval(secs => $2) where id = $1",
			uuid.UUID(p.db.ID), rule.Wait.Seconds())
	}

	for name, req := range map[string]databases.UpdateRequest{
		"no limit":                 {VolumeAutoGrow: new(true)},
		"a limit below the volume": {VolumeAutoGrow: new(true), VolumeAutoGrowLimitGiB: new(size - 1)},
		"a limit and turned off":   {VolumeAutoGrow: new(false), VolumeAutoGrowLimitGiB: &limit},
	} {
		if err := update(req); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Fatalf("growing by itself with %s = %v, want it refused as invalid", name, err)
		}
	}
	p.standby.fills(full, total)
	if grown := f.growFullVolumes(); grown != 0 || target() != size {
		t.Fatalf("a full volume without a limit grew %d times to %d GiB, want it left at %d", grown, target(), size)
	}
	if err := update(databases.UpdateRequest{VolumeAutoGrowLimitGiB: &limit}); err != nil {
		t.Fatal(err)
	}
	if got := f.get(p.db.ID).Volume; got.AutoGrowLimitGiB == nil || *got.AutoGrowLimitGiB != int(limit) || got.UsedBytes != full {
		t.Fatalf("the database's volume reads %+v, want the limit of %d GiB and the fullest node's %d bytes", got, limit, full)
	}
	p.standby.fills(full-1, total)
	if grown := f.growFullVolumes(); grown != 0 {
		t.Fatalf("a volume just under %d%% full grew, want it left alone", rule.AtPercent)
	}
	p.standby.fills(full, total)
	if grown := f.growFullVolumes(); grown != 1 || target() != size+step {
		t.Fatalf("the full volume grew %d times to %d GiB, want one step to %d on every node", grown, target(), size+step)
	}
	if grown := f.growFullVolumes(); grown != 0 {
		t.Fatalf("the volume grew again %d times before its wait of %s passed", grown, rule.Wait)
	}
	if err := update(databases.UpdateRequest{VolumeGiB: new(limit + 1)}); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("growing past the limit by hand = %v, want it refused until the limit is raised", err)
	}
	waited()
	if grown := f.growFullVolumes(); grown != 0 {
		t.Fatalf("a volume whose last step no node holds yet grew %d times more", grown)
	}
	f.Passes()
	p.standby.fills(full, total)
	if grown := f.growFullVolumes(); grown != 1 || target() != limit {
		t.Fatalf("after the wait the volume grew %d times to %d GiB, want it to stop at its limit of %d", grown, target(), limit)
	}
	waited()
	f.Passes()
	p.standby.fills(full, total)
	if grown := f.growFullVolumes(); grown != 0 {
		t.Fatalf("a volume at its limit grew %d times", grown)
	}
	if err := update(databases.UpdateRequest{VolumeAutoGrow: new(false)}); err != nil {
		t.Fatal(err)
	}
	if got := f.get(p.db.ID).Volume; got.AutoGrowLimitGiB != nil {
		t.Fatalf("with growing turned off the volume still names a limit: %+v", got)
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
	for range f.keptBackups() - 1 {
		f.backUp(p.db)
	}
	if pass := f.takeBackups(); pass.Expired != 1 {
		t.Fatalf("the backup pass expired %d backups, want the old primary's, which the promoted node's replace", pass.Expired)
	}
	if got := f.backup(first.ID); got.ExpiresAt == nil {
		t.Fatalf("the old primary's backup %+v was kept after as many newer backups of the database as its plan keeps", got)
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

func TestEveryNodeOfADatabaseRunsItsEngineAsAUidNoOtherDatabaseHolds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owners := map[uint32]databases.ID{}
	for _, name := range []string{"orders", "events"} {
		db, err := f.databases.Create(t.Context(), f.ws, databases.CreateRequest{
			Name: name, Engine: apitypes.Postgres, Size: smallest(), Mode: databases.ModeDurable, VolumeGiB: new(int32(20)), HighAvailability: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range f.nodes(db.ID) {
			engine := f.Place(databases.Database{ID: n.ID, Workload: n.Workload, Volume: n.Volume})
			commands, err := f.execution.HostCommands(t.Context(), engine.Host)
			if err != nil {
				t.Fatal(err)
			}
			at := slices.IndexFunc(commands.Start, func(s execution.StartCommand) bool { return uuid.UUID(s.Container) == engine.Container })
			if at < 0 || commands.Start[at].Database == nil {
				t.Fatalf("node %s of %s has no database start on its host", n.ID, name)
			}
			uid := commands.Start[at].Database.EngineUID
			if owner, held := owners[uid]; (held && owner != db.ID) || uid <= databases.PlatformUID {
				t.Fatalf("node %s of %s runs its engine as %d, want a uid above the platform's %d that no other database holds",
					n.ID, name, uid, databases.PlatformUID)
			}
			owners[uid] = db.ID
		}
	}
	if len(owners) != 2 {
		t.Errorf("the databases' engines run as %v, want one uid for each database", owners)
	}
}

func TestADeletedDatabasesEngineUidWaitsForItsContainersToStopAndConcurrentCreatesTakeDistinctOnes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	create := func(name string) (databases.ID, error) {
		db, err := f.databases.Create(t.Context(), f.ws, databases.CreateRequest{
			Name: name, Engine: apitypes.Valkey, Size: smallest(), Mode: databases.ModeCache,
		})
		return db.ID, err
	}
	uid := func(id databases.ID) uint32 {
		return uint32(dbtest.One[int64](t, f.pool, "select engine_uid::bigint from databases where id = $1", uuid.UUID(id)))
	}
	ids := make([]databases.ID, 4)
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for n := range ids {
		wg.Go(func() { ids[n], errs[n] = create(fmt.Sprintf("cache%d", n)) })
	}
	wg.Wait()
	held := map[uint32]bool{}
	for n, id := range ids {
		if errs[n] != nil {
			t.Fatal(errs[n])
		}
		held[uid(id)] = true
	}
	for want := databases.PlatformUID + 1; want <= databases.PlatformUID+uint32(len(ids)); want++ {
		if !held[want] {
			t.Fatalf("concurrent creates hold uids %v, want the %d lowest above %d", held, len(ids), databases.PlatformUID)
		}
	}
	freed := uid(ids[1])
	running := f.nodes(ids[1])[0]
	engine := f.Place(databases.Database{ID: running.ID, Workload: running.Workload, Volume: running.Volume})
	if _, err := f.databases.Delete(t.Context(), f.ws, ids[1], false); err != nil {
		t.Fatal(err)
	}
	while, err := create("while")
	if err != nil {
		t.Fatal(err)
	}
	if got := uid(while); got == freed {
		t.Errorf("a database created while the deleted one's container has not stopped runs as its uid %d", got)
	}
	dbtest.Exec(t, f.pool, "update containers set state = 'stopped', stopped_at = now(), stop_reason = 'stopped' where id = $1", engine.Container)
	next, err := create("later")
	if err != nil {
		t.Fatal(err)
	}
	if got := uid(next); got != freed {
		t.Errorf("the database created once the deleted one's container stopped runs as %d, want its %d", got, freed)
	}
}
