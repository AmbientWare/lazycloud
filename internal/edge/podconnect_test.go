package edge

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"io"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const podFixturePort = 5432

func podFixture(t *testing.T, pool *pgxpool.Pool, host uuid.UUID, name string, index int) (pod, dialer uuid.UUID) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ($1) returning id),
     a as (insert into apps (workspace_id, name, state) select id, 'shop', 'active' from ws returning id),
     w as (insert into workloads (app_id, kind, name, desired_state)
           select a.id, k, k, 'active' from a, unnest(array['pod', 'endpoint']) k returning id, kind),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, case kind when 'pod' then jsonb_build_object('pod', jsonb_build_object('ports', jsonb_build_object('db', $3::int)))
                              else '{}'::jsonb end, sha256(id::text::bytea), sha256('src') from w
           returning id, workload_id),
     c as (insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
           select ws.id, r.id, r.workload_id, 'ready', $2, now(), 1, 1000, 1 << 28
           from ws, r join w on w.id = r.workload_id where w.kind = 'endpoint' returning id)
select (select id from w where kind = 'pod'), c.id from c`, name, host, podFixturePort).Scan(&pod, &dialer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `
update workloads w set active_release_id = r.id from releases r, containers c
where r.workload_id = w.id and c.id = $1 and w.app_id = (select app_id from workloads where id = c.workload_id)`, dialer); err != nil {
		t.Fatal(err)
	}
	addressed(t, pool, pod, index)
	return pod, dialer
}

func addressed(t *testing.T, pool *pgxpool.Pool, workload uuid.UUID, index int) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
insert into pod_addresses (workspace_id, index, workload_id)
select a.workspace_id, $2, w.id from workloads w join apps a on a.id = w.app_id where w.id = $1`, workload, index); err != nil {
		t.Fatal(err)
	}
}

func podAddress(index int) string {
	return netip.AddrFrom4([4]byte{198, 18, 0, byte(index)}).String()
}

func readyPodContainer(t *testing.T, pool *pgxpool.Pool, pod, host uuid.UUID) uuid.UUID {
	t.Helper()
	var container uuid.UUID
	if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
select a.workspace_id, w.active_release_id, w.id, 'ready', $2, now(), 1, 1000, 1 << 28
from workloads w join apps a on a.id = w.app_id where w.id = $1 returning id`, pod, host).Scan(&container); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `select pg_notify('lc_execution', $1::text)`, pod); err != nil {
		t.Fatal(err)
	}
	return container
}

type podCall struct {
	grpc.ServerStream
	ctx    context.Context
	up     chan *hostproto.PodConnectUp
	down   chan *hostproto.PodConnectDown
	result chan error
}

func (c *podCall) Context() context.Context { return c.ctx }

func (c *podCall) Send(down *hostproto.PodConnectDown) error {
	select {
	case c.down <- down:
		return nil
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

func (c *podCall) Recv() (*hostproto.PodConnectUp, error) {
	select {
	case up, ok := <-c.up:
		if !ok {
			return nil, io.EOF
		}
		return up, nil
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	}
}

func connectPod(t *testing.T, e *Edge, host, dialer uuid.UUID, address string, port int32) *podCall {
	t.Helper()
	call := &podCall{
		ctx: t.Context(), up: make(chan *hostproto.PodConnectUp, 4),
		down: make(chan *hostproto.PodConnectDown, 4), result: make(chan error, 1),
	}
	call.up <- &hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_Connect{Connect: &hostproto.PodConnect{
		ContainerId: dialer.String(), Address: address, Port: port,
	}}}
	s := e.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(host), true })
	go func() { call.result <- s.ConnectPod(call) }()
	return call
}

func (c *podCall) route(t *testing.T) *hostproto.PodRoute {
	t.Helper()
	select {
	case down := <-c.down:
		if down.GetRoute() == nil {
			t.Fatalf("the call answered %v; want a route", down)
		}
		return down.GetRoute()
	case err := <-c.result:
		t.Fatalf("the call ended with %v; want a route", err)
	case <-time.After(testkit.WaitLimit):
		t.Fatal("timed out waiting for the route")
	}
	return nil
}

func TestAContainerConnectsOnlyToPortsOfItsWorkspacesPods(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	host, elsewhere := dbtest.NewHost(t, pool, 4000, 1<<32), dbtest.NewHost(t, pool, 4000, 1<<32)
	pod, dialer := podFixture(t, pool, host, "mine", 1)
	podFixture(t, pool, host, "theirs", 2)
	var endpoint, stopped uuid.UUID
	if err := pool.QueryRow(t.Context(), `
with e as (select w.id, w.app_id from containers c join workloads w on w.id = c.workload_id where c.id = $1),
     s as (insert into workloads (app_id, kind, name, desired_state, active_release_id)
           select e.app_id, 'pod', 'stopped', 'stopped', p.active_release_id from e, workloads p where p.id = $2 returning id)
select e.id, s.id from e, s`, dialer, pod).Scan(&endpoint, &stopped); err != nil {
		t.Fatal(err)
	}
	addressed(t, pool, endpoint, 3)
	addressed(t, pool, stopped, 4)
	limit := func(set string) uuid.UUID {
		var limited uuid.UUID
		if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
select workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes from containers where id = $1
returning id`, dialer).Scan(&limited); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `update containers set `+set+` where id = $1`, limited); err != nil {
			t.Fatal(err)
		}
		return limited
	}
	blocked, allowListed := limit("block_network = true"), limit("allow_list = '{10.0.0.0/8}'")
	dbtest.OwnWorkspaces(t, pool)

	for name, tc := range map[string]struct {
		host, dialer uuid.UUID
		address      string
		port         int32
		want         codes.Code
	}{
		"an address only another workspace's pod has": {host, dialer, podAddress(2), podFixturePort, codes.NotFound},
		"an address that is no pod's":                 {host, dialer, "10.0.0.1", podFixturePort, codes.NotFound},
		"the address of a workload that is no pod":    {host, dialer, podAddress(3), podFixturePort, codes.NotFound},
		"the address of a stopped pod":                {host, dialer, podAddress(4), podFixturePort, codes.NotFound},
		"a port the pod does not declare":             {host, dialer, podAddress(1), podFixturePort + 1, codes.NotFound},
		"a container of another host":                 {elsewhere, dialer, podAddress(1), podFixturePort, codes.NotFound},
		"a container with a blocked network":          {host, blocked, podAddress(1), podFixturePort, codes.PermissionDenied},
		"a container with an allow list":              {host, allowListed, podAddress(1), podFixturePort, codes.PermissionDenied},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call := connectPod(t, e, tc.host, tc.dialer, tc.address, tc.port)
			select {
			case err := <-call.result:
				if status.Code(err) != tc.want {
					t.Fatalf("the connection ended with %v; want %s", err, tc.want)
				}
			case down := <-call.down:
				t.Fatalf("the connection was answered with %v; want %s", down, tc.want)
			case <-time.After(testkit.WaitLimit):
				t.Fatal("timed out waiting for the refusal")
			}
		})
	}
	t.Cleanup(func() {
		var woken int
		if err := pool.QueryRow(context.WithoutCancel(t.Context()), `select count(*) from pod_states where woken_at is not null`).Scan(&woken); err != nil || woken != 0 {
			t.Errorf("refused connections woke %d pods (%v); want none", woken, err)
		}
	})
}

func TestAPodConnectionWakesTheStoppedPodAndHoldsItsContainer(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	e := newTestEdgeConfig(t, pool, Config{PodTicketKey: signer})
	go func() { _ = e.Run(t.Context()) }()
	host, podHost := dbtest.NewHost(t, pool, 4000, 1<<32), dbtest.NewHost(t, pool, 4000, 1<<32)
	certificate := sha256.Sum256([]byte("certificate"))
	if _, err := pool.Exec(t.Context(), `update hosts set pod_address = '10.86.0.9:12123', pod_certificate = $2 where id = $1`,
		podHost, certificate[:]); err != nil {
		t.Fatal(err)
	}
	pod, dialer := podFixture(t, pool, host, "mine", 1)
	dbtest.OwnWorkspaces(t, pool)

	call := connectPod(t, e, host, dialer, podAddress(1), podFixturePort)
	testkit.Eventually(t, "the connection wakes the pod", func() bool {
		var woken bool
		return pool.QueryRow(t.Context(), `select woken_at is not null from pod_states where workload_id = $1`, pod).Scan(&woken) == nil && woken
	})
	container := readyPodContainer(t, pool, pod, podHost)

	route := call.route(t)
	if route.GetContainerId() != container.String() || route.GetAddress() != "10.86.0.9:12123" || string(route.GetCertificate()) != string(certificate[:]) {
		t.Fatalf("the route is %v; want container %s at the pod host's endpoint", route, container)
	}
	workspace := dbtest.One[uuid.UUID](t, pool, `select workspace_id from containers where id = $1`, container)
	ticket, err := hostproto.OpenPodTicket(public, route.GetTicket(), time.Now())
	if err != nil || ticket.Container != container || ticket.Workspace != workspace || ticket.Port != podFixturePort {
		t.Fatalf("the ticket opens as %+v (%v); want container %s of workspace %s, port %d", ticket, err, container, workspace, podFixturePort)
	}
	held := func() bool {
		var live bool
		return pool.QueryRow(t.Context(), `select expires_at > now() from container_leases where container_id = $1`, container).Scan(&live) == nil && live
	}
	testkit.Eventually(t, "the connection holds the pod's container", held)

	close(call.up)
	if err := <-call.result; err != nil {
		t.Fatalf("the call ended with %v", err)
	}
}

func TestAConnectionThatWaitsReachesTheNodeItsAddressMovesTo(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	go func() { _ = e.Run(t.Context()) }()
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	primary, dialer := podFixture(t, pool, host, "mine", 1)
	dbtest.OwnWorkspaces(t, pool)
	standby := dbtest.One[uuid.UUID](t, pool, `
with w as (insert into workloads (app_id, kind, name, desired_state) select app_id, kind, 'standby', 'active' from workloads where id = $1 returning id),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select w.id, 1, old.spec, sha256('standby'), old.source_sha256 from w, releases old where old.workload_id = $1 returning id, workload_id)
select workload_id from r`, primary)
	dbtest.Exec(t, pool, `update workloads w set active_release_id = r.id from releases r where r.workload_id = w.id and w.id = $1`, standby)

	call := connectPod(t, e, host, dialer, podAddress(1), podFixturePort)
	testkit.Eventually(t, "the connection waits for the stopped primary", func() bool {
		var woken bool
		return pool.QueryRow(t.Context(), `select woken_at is not null from pod_states where workload_id = $1`, primary).Scan(&woken) == nil && woken
	})
	dbtest.Exec(t, pool, `update pod_addresses set workload_id = $2 where workload_id = $1`, primary, standby)
	promoted := readyPodContainer(t, pool, standby, host)
	if got := call.route(t).GetContainerId(); got != promoted.String() {
		t.Fatalf("the waiting connection was routed to %s; want the promoted node's container %s", got, promoted)
	}
	close(call.up)
}

func TestAPodsHostIsReachedDirectlyOnlyFromAFleetHostOfItsConnectionAndRegion(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	connection := func() uuid.UUID {
		return dbtest.One[uuid.UUID](t, pool, `
with u as (insert into users (email) values ('c-' || gen_random_uuid() || '@example.com') returning id)
insert into cloud_connections (account_id, aws_account_id, phase) select id, '111122223333', 'ready' from u returning id`)
	}
	mine, theirs := connection(), connection()
	type place struct {
		kind       string
		connection *uuid.UUID
		region     string
	}
	fleet := place{kind: "platform", region: "us-east-1"}
	for name, tc := range map[string]struct {
		from, to place
		direct   bool
	}{
		"between platform hosts of one region":          {fleet, fleet, true},
		"between one connection's hosts of one region":  {place{"connection", &mine, "us-east-1"}, place{"connection", &mine, "us-east-1"}, true},
		"between machines":                              {place{kind: "machine"}, place{kind: "machine"}, false},
		"from a platform host to a machine":             {fleet, place{kind: "machine", region: "us-east-1"}, false},
		"from a connection's host to a platform host":   {place{"connection", &mine, "us-east-1"}, fleet, false},
		"between the hosts of two connections":          {place{"connection", &mine, "us-east-1"}, place{"connection", &theirs, "us-east-1"}, false},
		"between platform hosts of two regions":         {fleet, place{kind: "platform", region: "us-west-2"}, false},
		"between one connection's hosts of two regions": {place{"connection", &mine, "us-east-1"}, place{"connection", &mine, "us-west-2"}, false},
	} {
		host, podHost := dbtest.NewHost(t, pool, 4000, 1<<32), dbtest.NewHost(t, pool, 4000, 1<<32)
		certificate := sha256.Sum256([]byte(name))
		for id, at := range map[uuid.UUID]place{host: tc.from, podHost: tc.to} {
			dbtest.Exec(t, pool, `update hosts set kind = $2, connection_id = $3, region = $4, pod_address = '10.86.0.9:12123', pod_certificate = $5 where id = $1`,
				id, at.kind, at.connection, at.region, certificate[:])
		}
		pod, dialer := podFixture(t, pool, host, "w-"+uuid.NewString()[:8], 1)
		container := readyPodContainer(t, pool, pod, podHost)
		dbtest.OwnWorkspaces(t, pool)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call := connectPod(t, e, host, dialer, podAddress(1), podFixturePort)
			route := call.route(t)
			if direct := route.GetAddress() != "" && len(route.GetTicket()) != 0; route.GetContainerId() != container.String() || direct != tc.direct {
				t.Fatalf("the route is %v; want container %s and a direct path only if %t", route, container, tc.direct)
			}
			close(call.up)
			if err := <-call.result; err != nil {
				t.Fatalf("the call ended with %v", err)
			}
		})
	}
}

type echoingStream struct {
	grpc.ServerStream
	ctx context.Context
	up  chan *hostproto.ForwardUp
}

func (s *echoingStream) Context() context.Context { return s.ctx }

func (s *echoingStream) Send(down *hostproto.ForwardDown) error {
	switch body := down.GetBody().(type) {
	case *hostproto.ForwardDown_Head:
		s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: http.StatusSwitchingProtocols}}}
	case *hostproto.ForwardDown_Data:
		s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Data{Data: body.Data}}
	case *hostproto.ForwardDown_End:
		s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}
	}
	return nil
}

func (s *echoingStream) Recv() (*hostproto.ForwardUp, error) {
	select {
	case up := <-s.up:
		return up, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func TestAPodConnectionWithoutADirectPathIsRelayedThroughTheServer(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	host, podHost := dbtest.NewHost(t, pool, 4000, 1<<32), dbtest.NewHost(t, pool, 4000, 1<<32)
	pod, dialer := podFixture(t, pool, host, "mine", 1)
	container := readyPodContainer(t, pool, pod, podHost)
	dbtest.OwnWorkspaces(t, pool)
	parkStreams(t, e, podHost, func(ctx context.Context) hostproto.HostData_ForwardServer {
		return &echoingStream{ctx: ctx, up: make(chan *hostproto.ForwardUp, 16)}
	})

	call := connectPod(t, e, host, dialer, podAddress(1), podFixturePort)
	if route := call.route(t); route.GetContainerId() != container.String() || route.GetAddress() != "" || len(route.GetTicket()) != 0 {
		t.Fatalf("the route is %v; want container %s and no direct path to a host that accepts none", route, container)
	}
	call.up <- &hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_Relay{Relay: &hostproto.PodRelay{}}}
	call.up <- &hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_Data{Data: []byte("ping")}}
	call.up <- &hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_End{End: &hostproto.End{}}}
	var got []byte
	result, returned := call.result, false
	for ended := false; !ended; {
		select {
		case down := <-call.down:
			got = append(got, down.GetData()...)
			ended = down.GetEnd() != nil
		case err := <-result:
			if err != nil {
				t.Fatalf("the relay ended with %v after %q", err, got)
			}
			result, returned = nil, true
		case <-time.After(testkit.WaitLimit):
			t.Fatalf("timed out waiting for the relayed bytes after %q", got)
		}
	}
	if string(got) != "ping" {
		t.Fatalf("the relay carried back %q; want ping", got)
	}
	if !returned {
		if err := <-call.result; err != nil {
			t.Fatalf("the call ended with %v", err)
		}
	}
}
