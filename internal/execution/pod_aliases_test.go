package execution

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func podBeside(t *testing.T, pool *pgxpool.Pool, workspace identity.WorkspaceID, name string) releaseFixture {
	t.Helper()
	f := releaseFixture{workspace: workspace}
	err := pool.QueryRow(t.Context(), `
with app as (insert into apps (workspace_id, name, state) values ($1, 'site', 'active') returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state, next_version) select id, 'pod', $2, 'active', 2 from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{"resources": {"cpu_millis": 1000, "memory_mib": 512}, "pod": {"kind": "pod"}}', sha256('spec'), sha256('src')
             from wl returning id)
select app.id, wl.id, rel.id from app, wl, rel`, uuid.UUID(workspace), name).Scan(&f.app, &f.workload, &f.release)
	if err != nil {
		t.Fatalf("insert pod %s.site: %v", name, err)
	}
	dbtest.Exec(t, pool, "update workloads set active_release_id = $2 where id = $1", f.workload, f.release)
	return f
}

func nodeBeside(t *testing.T, pool *pgxpool.Pool, workspace identity.WorkspaceID, name string, replicaOf *uuid.UUID) releaseFixture {
	t.Helper()
	rows := dbtest.NewDatabase(t, pool, dbtest.Database{Workspace: uuid.UUID(workspace), Name: name, ReplicaOf: replicaOf})
	return releaseFixture{workspace: workspace, app: rows.App, workload: rows.Workload, release: rows.Release}
}

func aliasAddress(t *testing.T, pool *pgxpool.Pool, workspace identity.WorkspaceID, alias string) netip.Addr {
	t.Helper()
	return podAddress(dbtest.One[int32](t, pool, "select index from pod_addresses where workspace_id = $1 and alias = $2", uuid.UUID(workspace), alias))
}

func TestADatabaseNodeReachesTheAliasesOfItsOwnClusterAndNothingElse(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := NewExecution(pool)
	orders := deployedDatabase(t, pool, false)
	ws := orders.workspace
	ordersID := dbtest.One[uuid.UUID](t, pool, "select id from databases where workload_id = $1", orders.workload)
	standby := nodeBeside(t, pool, ws, "orders_r1", &ordersID)
	billing := nodeBeside(t, pool, ws, "billing", nil)
	web := podBeside(t, pool, ws, "web")
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return PodsChanged(ctx, tx, ws) }); err != nil {
		t.Fatal(err)
	}
	primaryHost, primaryContainer := placedContainer(t, pool, orders.releaseFixture, ContainerReady, 1)
	standbyHost, standbyContainer := placedContainer(t, pool, standby, ContainerReady, 1)
	billingHost, billingContainer := placedContainer(t, pool, billing, ContainerReady, 1)
	userHost, userContainer := placedContainer(t, pool, web, ContainerReady, 1)
	ordersAt, billingAt := aliasAddress(t, pool, ws, "orders"), aliasAddress(t, pool, ws, "billing")
	webAt := podAddress(dbtest.One[int32](t, pool, "select index from pod_addresses where workload_id = $1", web.workload))

	for _, c := range []struct {
		name      string
		host      compute.HostID
		container ContainerID
		address   netip.Addr
		refused   error
		reaches   uuid.UUID
	}{
		{name: "the standby to its cluster's alias", host: standbyHost, container: standbyContainer, address: ordersAt, reaches: orders.workload},
		{name: "the primary to its cluster's alias", host: primaryHost, container: primaryContainer, address: ordersAt, reaches: orders.workload},
		{name: "a node to another database's alias", host: standbyHost, container: standbyContainer, address: billingAt, refused: ErrNetworkLimited},
		{name: "another database's node to the cluster's alias", host: billingHost, container: billingContainer, address: ordersAt, refused: ErrNetworkLimited},
		{name: "a node to an ordinary pod", host: standbyHost, container: standbyContainer, address: webAt, refused: ErrNetworkLimited},
		{name: "a user container to a database's alias", host: userHost, container: userContainer, address: ordersAt, reaches: orders.workload},
	} {
		route, err := e.PodConnection(ctx, c.host, c.container, c.address)
		if !errors.Is(err, c.refused) || route.Workload != c.reaches {
			t.Errorf("%s = workload %s, %v; want workload %s, %v", c.name, route.Workload, err, c.reaches, c.refused)
		}
	}

	names := func(host compute.HostID) map[string]netip.Addr {
		t.Helper()
		networks, unnamed, err := e.InternalNetworks(ctx, host)
		if err != nil || len(networks) != 1 || len(unnamed) != 0 {
			t.Fatalf("the networks of host %s = %+v, unnamed %v, %v; want one network", host, networks, unnamed, err)
		}
		out := map[string]netip.Addr{}
		for _, pod := range networks[0].Pods {
			out[pod.Name] = pod.Address
		}
		return out
	}
	if got := names(standbyHost); len(got) != 1 || got["orders.db.internal"] != ordersAt {
		t.Errorf("the standby is named %v, want only orders.db.internal at %s", got, ordersAt)
	}
	if got := names(userHost); len(got) != 3 || got["orders.db.internal"] != ordersAt || got["billing.db.internal"] != billingAt ||
		got["web.site.internal"] != webAt {
		t.Errorf("a user container is named %v, want the two databases' aliases and the pod, and no name for a node", got)
	}
}

func TestARepointedAliasTakesNewConnectionsToItsNewPodAtTheSameAddress(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := NewExecution(pool)
	orders := deployedDatabase(t, pool, false)
	ws := orders.workspace
	ordersID := dbtest.One[uuid.UUID](t, pool, "select id from databases where workload_id = $1", orders.workload)
	standby := nodeBeside(t, pool, ws, "orders_r1", &ordersID)
	web := podBeside(t, pool, ws, "web")
	userHost, userContainer := placedContainer(t, pool, web, ContainerReady, 1)
	address := aliasAddress(t, pool, ws, "orders")
	reached := func() uuid.UUID {
		t.Helper()
		route, err := e.PodConnection(ctx, userHost, userContainer, address)
		if err != nil {
			t.Fatal(err)
		}
		return route.Workload
	}
	if got := reached(); got != orders.workload {
		t.Fatalf("the alias reaches workload %s before the repoint, want the database's %s", got, orders.workload)
	}

	notified := dbtest.Listen(t, pool, database.ChannelPodNames)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return RepointPodAlias(ctx, tx, ws, "orders", standby.workload) }); err != nil {
		t.Fatal(err)
	}
	if n := notified(); n.Payload != userHost.String() {
		t.Errorf("the repoint woke %q, want the workspace's host %s", n.Payload, userHost)
	}
	if got := reached(); got != standby.workload {
		t.Errorf("a connection after the repoint reaches workload %s, want the standby's %s", got, standby.workload)
	}
	if now := aliasAddress(t, pool, ws, "orders"); now != address {
		t.Errorf("the alias moved from %s to %s", address, now)
	}

	stranger := deployedDatabase(t, pool, false)
	for name, c := range map[string]struct {
		alias    string
		workload uuid.UUID
		want     error
	}{
		"to an ordinary pod":              {alias: "orders", workload: web.workload},
		"to another workspace's database": {alias: "orders", workload: stranger.workload},
		"of an alias nobody allocated":    {alias: "missing", workload: orders.workload, want: ErrNotFound},
	} {
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return RepointPodAlias(ctx, tx, ws, c.alias, c.workload) })
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("a repoint %s = %v, want it refused", name, err)
		}
	}
	if got := reached(); got != standby.workload {
		t.Errorf("the alias reaches workload %s after refused repoints, want the standby's %s still", got, standby.workload)
	}
}

func TestAnAliasBelongsToOneLivePodAndKeepsItsAddress(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	orders := deployedDatabase(t, pool, false)
	ws := orders.workspace
	ordersID := dbtest.One[uuid.UUID](t, pool, "select id from databases where workload_id = $1", orders.workload)
	standby := nodeBeside(t, pool, ws, "orders_r1", &ordersID)
	web := podBeside(t, pool, ws, "web")
	allocate := func(alias string, workload uuid.UUID) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return AllocatePodAlias(ctx, tx, ws, alias, workload) })
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return PodsChanged(ctx, tx, ws) }); err != nil {
		t.Fatal(err)
	}

	if err := allocate("orders-ro", standby.workload); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.One[int](t, pool, "select count(distinct index)::int from pod_addresses where workspace_id = $1", uuid.UUID(ws)); n != 3 {
		t.Errorf("the database's alias, the pod and the new alias hold %d addresses, want 3", n)
	}
	read := aliasAddress(t, pool, ws, "orders-ro")

	if err := allocate("orders-ro", orders.workload); !errors.Is(err, ErrPodAliasTaken) {
		t.Errorf("allocating a live pod's alias to another pod = %v, want ErrPodAliasTaken", err)
	}
	if err := allocate("web", web.workload); err == nil {
		t.Error("an ordinary pod was given an alias, want only pods of system apps to have one")
	}
	if err := allocate("Orders", orders.workload); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Errorf("allocating an alias that is no host name label = %v, want it refused as invalid", err)
	}
	if got := dbtest.One[uuid.UUID](t, pool, "select workload_id from pod_addresses where workspace_id = $1 and alias = 'orders-ro'", uuid.UUID(ws)); got != standby.workload {
		t.Errorf("the alias routes to workload %s after refused allocations, want the standby's %s", got, standby.workload)
	}

	dbtest.Exec(t, pool, "update workloads set desired_state = 'deleted' where id = $1", standby.workload)
	if err := allocate("orders-ro", orders.workload); err != nil {
		t.Fatalf("allocating the alias of a deleted pod: %v", err)
	}
	if now := aliasAddress(t, pool, ws, "orders-ro"); now != read {
		t.Errorf("the alias of a deleted pod went to its next pod at %s, want the address it had, %s", now, read)
	}
}
