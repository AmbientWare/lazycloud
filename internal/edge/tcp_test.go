package edge

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const tcpTestHost = "tcp.lazycloud.localhost"

func tcpPodContainer(t *testing.T, pool *pgxpool.Pool, host uuid.UUID) uuid.UUID {
	t.Helper()
	var container uuid.UUID
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ('tcp') returning id),
     a as (insert into apps (workspace_id, name, state) select id, 'shop', 'active' from ws returning id),
     w as (insert into workloads (app_id, kind, name, desired_state) select id, 'pod', 'db', 'active' from a returning id),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, jsonb_build_object('authorized', false, 'pod', jsonb_build_object('tcp', true, 'ports', jsonb_build_object('db', $2::int))),
                  sha256('spec'), sha256('src') from w
           returning id, workload_id),
     c as (insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
           select ws.id, r.id, r.workload_id, 'ready', $1, now(), 1, 1000, 1 << 28 from ws, r returning id)
select id from c`, host, podFixturePort).Scan(&container)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `
update workloads w set active_release_id = c.release_id from containers c where c.id = $1 and w.id = c.workload_id`, container); err != nil {
		t.Fatal(err)
	}
	return container
}

func tcpCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		DNSNames:     []string{"*." + tcpTestHost},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}

func TestATCPPodIsReachedOverTLSHoweverAPostgresClientAsksForIt(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdgeConfig(t, pool, Config{RequestFlush: RequestFlush, MissReloadInterval: MissReloadInterval, TCPURL: "tls://" + tcpTestHost + ":1995"})
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	container := tcpPodContainer(t, pool, host)
	dbtest.OwnWorkspaces(t, pool)
	hostStreams := e.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(host), true })
	certificate, roots := tcpCertificate(t)
	listener := testkit.Listen(t)
	served := make(chan error, 1)
	go func() { served <- e.ServeTCP(t.Context(), listener, TCPConfig{Certificate: certificate}) }()
	t.Cleanup(func() {
		if err := <-served; err != nil {
			t.Errorf("serving TCP ended with %v", err)
		}
	})

	type exchange struct{ send, answer string }
	for _, tc := range []struct {
		name     string
		before   []exchange
		offers   []string
		selected string
	}{
		{name: "TLS from the first byte"},
		{name: "SSLRequest", before: []exchange{{postgresSSLRequest, "S"}}},
		{name: "GSSENCRequest then SSLRequest", before: []exchange{{postgresGSSENCRequest, "N"}, {postgresSSLRequest, "S"}}},
		{name: "direct TLS offering postgresql", offers: []string{postgresALPN}, selected: postgresALPN},
		{name: "SSLRequest offering postgresql", before: []exchange{{postgresSSLRequest, "S"}}, offers: []string{postgresALPN}, selected: postgresALPN},
		{name: "TLS offering only another protocol", offers: []string{"h2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forwarded := make(chan error, 1)
			go func() {
				forwarded <- hostStreams.Forward(&echoingStream{ctx: t.Context(), up: make(chan *hostproto.ForwardUp, 16)})
			}()
			testkit.Eventually(t, "the pod's host parks a stream", func() bool { return e.hosts.connected(host) })
			raw, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = raw.Close() }()
			if err := raw.SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
				t.Fatal(err)
			}
			for _, step := range tc.before {
				if _, err := raw.Write([]byte(step.send)); err != nil {
					t.Fatal(err)
				}
				answer := make([]byte, 1)
				if _, err := io.ReadFull(raw, answer); err != nil || string(answer) != step.answer {
					t.Fatalf("%x was answered %q, %v; want %q", step.send, answer, err, step.answer)
				}
			}
			conn := tls.Client(raw, &tls.Config{
				RootCAs:    roots,
				ServerName: container.String() + "-" + strconv.Itoa(podFixturePort) + "." + tcpTestHost,
				NextProtos: tc.offers,
				MinVersion: tls.VersionTLS12,
			})
			if err := conn.HandshakeContext(t.Context()); err != nil {
				t.Fatalf("the TLS handshake failed: %v", err)
			}
			if got := conn.ConnectionState().NegotiatedProtocol; got != tc.selected {
				t.Fatalf("the edge selected ALPN %q; want %q", got, tc.selected)
			}
			if _, err := conn.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			echo := make([]byte, 4)
			if _, err := io.ReadFull(conn, echo); err != nil || string(echo) != "ping" {
				t.Fatalf("the pod answered %q, %v; want ping", echo, err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-forwarded; err != nil {
				t.Fatalf("the host stream ended with %v", err)
			}
		})
	}
}

type namingStream struct {
	grpc.ServerStream
	ctx context.Context
	up  chan *hostproto.ForwardUp
}

func (s *namingStream) Context() context.Context { return s.ctx }

func (s *namingStream) Send(down *hostproto.ForwardDown) error {
	switch body := down.GetBody().(type) {
	case *hostproto.ForwardDown_Head:
		s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: http.StatusSwitchingProtocols}}}
		s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Data{Data: []byte(body.Head.GetContainerId())}}
	case *hostproto.ForwardDown_End:
		s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}
	}
	return nil
}

func (s *namingStream) Recv() (*hostproto.ForwardUp, error) {
	select {
	case up := <-s.up:
		return up, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func databaseNode(t *testing.T, pool *pgxpool.Pool, workspace uuid.UUID, name string, replicaOf *uuid.UUID, host uuid.UUID) (dbtest.DatabaseRows, uuid.UUID) {
	t.Helper()
	rows := dbtest.NewDatabase(t, pool, dbtest.Database{Workspace: workspace, Name: name, ReplicaOf: replicaOf, Spec: apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindPod, Name: name, Authorized: new(true),
		Pod: &apitypes.PodSpec{
			Kind: apitypes.PodKindDatabase, Tcp: new(false), Ports: &map[string]int{"postgres": podFixturePort},
			Database: &apitypes.PodDatabase{Engine: apitypes.Postgres},
		},
	}})
	return rows, readyPodContainer(t, pool, rows.Workload, host)
}

func TestADatabaseAnswersOnTheTCPEdgeOnlyUnderAPublishedAliasWhichItFollows(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := newTestEdgeConfig(t, pool, Config{RequestFlush: RequestFlush, MissReloadInterval: MissReloadInterval, TCPURL: "tls://" + tcpTestHost + ":1995"})
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	acme, other := dbtest.NewWorkspace(t, pool, "acme"), dbtest.NewWorkspace(t, pool, "other")
	orders, primary := databaseNode(t, pool, acme, "orders", nil, host)
	replica, standby := databaseNode(t, pool, acme, "orders_r1", &orders.ID, host)
	theirsRows, theirs := databaseNode(t, pool, other, "orders", nil, host)
	dbtest.OwnWorkspaces(t, pool)
	recording := make(chan struct{})
	go func() { e.writeRequests(ctx); close(recording) }()
	in := func(do func(tx pgx.Tx) error) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, do); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(workspace uuid.UUID) (id uuid.UUID) {
		t.Helper()
		in(func(tx pgx.Tx) (err error) {
			id, err = execution.PublishPodAlias(ctx, tx, identity.WorkspaceID(workspace), "orders")
			return err
		})
		return id
	}

	parkStreams(t, e, host, func(ctx context.Context) hostproto.HostData_ForwardServer {
		return &namingStream{ctx: ctx, up: make(chan *hostproto.ForwardUp, 16)}
	})
	certificate, roots := tcpCertificate(t)
	listener := testkit.Listen(t)
	served := make(chan error, 1)
	go func() { served <- e.ServeTCP(ctx, listener, TCPConfig{Certificate: certificate}) }()
	t.Cleanup(func() {
		<-recording
		if err := <-served; err != nil {
			t.Errorf("serving TCP ended with %v", err)
		}
	})
	reached := func(id uuid.UUID, port int) string {
		t.Helper()
		testkit.Eventually(t, "the databases' host parks a stream", func() bool { return e.hosts.connected(host) })
		raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Close() }()
		if err := raw.SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
			t.Fatal(err)
		}
		conn := tls.Client(raw, &tls.Config{RootCAs: roots, ServerName: e.tcp.Host(id, port), MinVersion: tls.VersionTLS12})
		if err := conn.HandshakeContext(ctx); err != nil {
			t.Fatalf("the TLS handshake failed: %v", err)
		}
		container := make([]byte, len(uuid.Nil.String()))
		switch _, err := io.ReadFull(conn, container); {
		case errors.Is(err, io.EOF):
			return "nothing"
		case err != nil:
			t.Fatalf("reading from %s: %v", e.tcp.Host(id, port), err)
		}
		return string(container)
	}
	unreachable := func(when string, ids ...uuid.UUID) {
		t.Helper()
		for _, id := range append(ids, primary, orders.Release, standby, replica.Release, orders.Workload, orders.ID) {
			if got := reached(id, podFixturePort); got != "nothing" {
				t.Fatalf("%s the name of %s reached %s, want nothing", when, id, got)
			}
		}
	}

	unreachable("before the database is published")
	public := publish(acme)
	if got := reached(public, podFixturePort); got != primary.String() {
		t.Fatalf("the published name reached %s, want the primary's container %s", got, primary)
	}
	if again := publish(acme); again != public {
		t.Fatalf("publishing the published alias again named it %s, want it to keep %s", again, public)
	}
	if got := reached(public, podFixturePort+1); got != "nothing" {
		t.Fatalf("the published name reached %s on a port the database does not serve, want nothing", got)
	}
	unreachable("while the database is published")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "http://"+public.String()+"-"+strconv.Itoa(podFixturePort)+".lazycloud.localhost:8082/", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("the published name answered %d over HTTP, want it to route nowhere", w.Code)
	}

	publicTheirs := publish(other)
	if got, own := reached(publicTheirs, podFixturePort), reached(public, podFixturePort); got != theirs.String() || own != primary.String() {
		t.Fatalf("another workspace's published name reached %s and this one's %s, want each its own database", got, own)
	}

	in(func(tx pgx.Tx) error {
		return execution.RepointPodAlias(ctx, tx, identity.WorkspaceID(acme), "orders", replica.Workload)
	})
	if got := reached(public, podFixturePort); got != standby.String() {
		t.Fatalf("after the alias moved, the published name reached %s, want the new primary's container %s", got, standby)
	}

	dbtest.Exec(t, pool, "update workloads set desired_state = 'stopped' where id = $1", replica.Workload)
	unreachable("while the database is stopped", public)
	dbtest.Exec(t, pool, "update workloads set desired_state = 'active' where id = $1", replica.Workload)

	in(func(tx pgx.Tx) error {
		return execution.UnpublishPodAlias(ctx, tx, identity.WorkspaceID(acme), "orders")
	})
	unreachable("after the database is unpublished", public)
	if got := reached(publicTheirs, podFixturePort); got != theirs.String() {
		t.Fatalf("after this workspace unpublished its database, the other's name reached %s, want its own %s", got, theirs)
	}
	if again := publish(acme); again == public || reached(again, podFixturePort) != standby.String() {
		t.Fatalf("published again the alias is named %s and reaches %s, want a new name that reaches %s", again, reached(again, podFixturePort), standby)
	}
	unreachable("after the database is published under a new name", public)

	sent := int64(len(uuid.Nil.String()))
	want := map[egressKey]int64{
		{workspace: acme, app: orders.App, workload: orders.Workload}:          2 * sent,
		{workspace: acme, app: replica.App, workload: replica.Workload}:        2 * sent,
		{workspace: other, app: theirsRows.App, workload: theirsRows.Workload}: 2 * sent,
	}
	testkit.Eventually(t, "what each database sent its clients is recorded as its egress", func() bool {
		return maps.Equal(billedTo(t, pool), want)
	})
}

func resp(args ...string) string {
	out := "*" + strconv.Itoa(len(args)) + "\r\n"
	for _, arg := range args {
		out += "$" + strconv.Itoa(len(arg)) + "\r\n" + arg + "\r\n"
	}
	return out
}

func TestAValkeyClientReachesItsPublicDatabaseWhetherOrNotItSendsTheServerName(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := newTestEdgeConfig(t, pool, Config{RequestFlush: RequestFlush, MissReloadInterval: MissReloadInterval, TCPURL: "tls://" + tcpTestHost + ":1995"})
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	acme := dbtest.NewWorkspace(t, pool, "acme")
	rows := dbtest.NewDatabase(t, pool, dbtest.Database{Workspace: acme, Name: "cache", Engine: apitypes.Valkey, Spec: apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindPod, Name: "cache", Authorized: new(true),
		Pod: &apitypes.PodSpec{
			Kind: apitypes.PodKindDatabase, Tcp: new(false), Ports: &map[string]int{"valkey": podFixturePort},
			Database: &apitypes.PodDatabase{Engine: apitypes.Valkey},
		},
	}})
	readyPodContainer(t, pool, rows.Workload, host)
	dbtest.OwnWorkspaces(t, pool)
	var public uuid.UUID
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
		public, err = execution.PublishPodAlias(ctx, tx, identity.WorkspaceID(acme), "cache")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	parkStreams(t, e, host, func(ctx context.Context) hostproto.HostData_ForwardServer {
		return &echoingStream{ctx: ctx, up: make(chan *hostproto.ForwardUp, 16)}
	})
	certificate, _ := tcpCertificate(t)
	listener := testkit.Listen(t)
	served := make(chan error, 1)
	go func() { served <- e.ServeTCP(ctx, listener, TCPConfig{Certificate: certificate}) }()
	t.Cleanup(func() {
		if err := <-served; err != nil {
			t.Errorf("serving TCP ended with %v", err)
		}
	})

	user := e.tcp.ValkeyUser(public, podFixturePort, "default")
	for _, tc := range []struct {
		name, serverName, send, want string
	}{
		{"AUTH without a server name", "", resp("AUTH", user, "pw") + resp("PING"), resp("AUTH", "default", "pw") + resp("PING")},
		{"HELLO without a server name", "", resp("HELLO", "3", "AUTH", user, "pw"), resp("HELLO", "3", "AUTH", "default", "pw")},
		{"AUTH with the server name", e.tcp.Host(public, podFixturePort), resp("AUTH", user, "pw"), resp("AUTH", "default", "pw")},
		{"a plain user with the server name", e.tcp.Host(public, podFixturePort), resp("AUTH", "default", "pw"), resp("AUTH", "default", "pw")},
		{"a plain user without a server name", "", resp("AUTH", "default", "pw"), ""},
		{"another target's label without a server name", "", resp("AUTH", e.tcp.ValkeyUser(rows.Workload, podFixturePort, "default"), "pw"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = raw.Close() }()
			if err := raw.SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
				t.Fatal(err)
			}
			// redis-cli sends no server name and checks no host name.
			conn := tls.Client(raw, &tls.Config{ServerName: tc.serverName, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
			if _, err := conn.Write([]byte(tc.send)); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(io.LimitReader(conn, int64(len(tc.want))))
			if tc.want == "" {
				got, err = io.ReadAll(conn)
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("the database received %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestTCPConnectionsAreBoundedPerTarget(t *testing.T) {
	t.Parallel()
	var targets tcpTargets
	busy, other := uuid.New(), uuid.New()
	for range maxTCPPerTarget {
		if !targets.take(busy) {
			t.Fatal("a target was refused below its bound")
		}
	}
	if targets.take(busy) {
		t.Fatal("a target took more than its bound")
	}
	if !targets.take(other) {
		t.Fatal("another target was refused")
	}
	targets.give(busy)
	if !targets.take(busy) {
		t.Fatal("a released slot was not reusable")
	}
}
