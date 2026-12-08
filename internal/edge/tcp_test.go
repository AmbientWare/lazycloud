package edge

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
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
