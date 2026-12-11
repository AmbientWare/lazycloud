package edge

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	maxTCPConnections   = 1024
	maxTCPPerTarget     = 128
	tcpHandshakeTimeout = 10 * time.Second

	// A Postgres client asks for TLS in plain text before its ClientHello: it
	// sends an SSLRequest and waits for S, and may first send a GSSENCRequest
	// that N declines. One set to sslnegotiation=direct sends neither and
	// requires this ALPN protocol.
	postgresSSLRequest    = "\x00\x00\x00\x08\x04\xd2\x16\x2f"
	postgresGSSENCRequest = "\x00\x00\x00\x08\x04\xd2\x16\x30"
	postgresALPN          = "postgresql"
)

// TCPConfig is where TCP pods answer.
type TCPConfig struct {
	// URL is the public tls://host:port base, such as
	// tls://tcp.lazycloud.run:1995.
	URL string
	// Certificate covers *.<host>.
	Certificate tls.Certificate
	// Tracer traces each relayed connection; nil records nothing.
	Tracer trace.Tracer
}

type TCPAddress struct {
	host string
	port string
}

func ParseTCPAddress(raw string) (TCPAddress, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "tls" || u.Hostname() == "" {
		return TCPAddress{}, fmt.Errorf("tcp URL %q must be tls://host[:port]", raw)
	}
	return TCPAddress{host: strings.ToLower(u.Hostname()), port: u.Port()}, nil
}

// Host is one label under the address's host, which is all the edge's
// wildcard certificate covers.
func (a TCPAddress) Host(id uuid.UUID, port int) string {
	return id.String() + "-" + strconv.Itoa(port) + "." + a.host
}

func (a TCPAddress) Port() (int, bool) {
	port, err := strconv.Atoi(a.port)
	return port, err == nil
}

func (e *Edge) tcpURL(id uuid.UUID, port int) string {
	if e.tcp.host == "" {
		return ""
	}
	host := e.tcp.Host(id, port)
	if e.tcp.port != "" {
		host = net.JoinHostPort(host, e.tcp.port)
	}
	return "tls://" + host
}

// ServeTCP relays TLS connections on listener to TCP pods until ctx ends.
func (e *Edge) ServeTCP(ctx context.Context, listener net.Listener, cfg TCPConfig) error {
	plain := &tls.Config{Certificates: []tls.Certificate{cfg.Certificate}, MinVersion: tls.VersionTLS12}
	postgres := plain.Clone()
	postgres.NextProtos = []string{postgresALPN}
	// crypto/tls refuses a client whose ALPN offer shares nothing with
	// NextProtos, so only a client that offers postgresql gets the list.
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if slices.Contains(hello.SupportedProtos, postgresALPN) {
			return postgres, nil
		}
		return plain, nil
	}}
	tracer := cfg.Tracer
	if tracer == nil {
		tracer = noop.NewTracerProvider().Tracer("")
	}
	slots := make(chan struct{}, maxTCPConnections)
	var conns sync.WaitGroup
	defer conns.Wait()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	for {
		raw, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept tcp connection: %w", err)
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = raw.Close()
			continue
		}
		conns.Go(func() {
			defer func() { <-slots }()
			e.relayTCP(ctx, raw, tlsConfig, tracer)
		})
	}
}

type peekedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p) //nolint:wrapcheck // crypto/tls compares a connection's read errors by identity.
}

func handshakeTCP(ctx context.Context, raw net.Conn, tlsConfig *tls.Config) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, tcpHandshakeTimeout)
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = raw.Close() })()
	reader := bufio.NewReaderSize(raw, 2*len(postgresSSLRequest))
	for declined := false; ; declined = true {
		head, err := reader.Peek(len(postgresSSLRequest))
		if err != nil {
			return nil, fmt.Errorf("read the start of a tcp connection: %w", err)
		}
		answer := ""
		switch {
		case string(head) == postgresSSLRequest:
			answer = "S"
		case string(head) == postgresGSSENCRequest && !declined:
			answer = "N"
		}
		if answer == "" {
			break
		}
		if _, err := reader.Discard(len(head)); err != nil {
			return nil, fmt.Errorf("read the start of a tcp connection: %w", err)
		}
		if _, err := raw.Write([]byte(answer)); err != nil {
			return nil, fmt.Errorf("answer a postgres tls request: %w", err)
		}
		if answer == "S" {
			break
		}
	}
	conn := tls.Server(&peekedConn{Conn: raw, reader: reader}, tlsConfig)
	if err := conn.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("tcp tls handshake: %w", err)
	}
	return conn, nil
}

func (e *Edge) relayTCP(ctx context.Context, raw net.Conn, tlsConfig *tls.Config, tracer trace.Tracer) {
	defer func() { _ = raw.Close() }()
	conn, err := handshakeTCP(ctx, raw, tlsConfig)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	sni := strings.ToLower(conn.ConnectionState().ServerName)
	label, ok := strings.CutSuffix(sni, "."+e.tcp.host)
	if !ok {
		return
	}
	id, port, ok := portLabel(label)
	if !ok {
		return
	}
	if !e.tcpTargets.take(id) {
		return
	}
	defer e.tcpTargets.give(id)
	ctx, span := telemetry.StartIn(ctx, tracer, "", "edge.tcp", trace.WithAttributes(attribute.Int("lazycloud.port", port)))
	defer span.End()
	t, err := e.resolveTCP(ctx, id, port)
	if err != nil {
		return
	}
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	container, host, err := e.podContainer(connCtx, t, time.Now().Add(PodConnectTimeout))
	if err != nil {
		e.logger.InfoContext(ctx, "tcp connection found no container", "sni", sni, "error", err)
		return
	}
	defer e.holds.hold(uuid.UUID(container))()
	tunnel, err := e.portTunnel(connCtx, host, uuid.UUID(container), port)
	if err != nil {
		return
	}
	flow := e.flows.open(egressKey{workspace: uuid.UUID(t.workspace), app: t.appID, workload: t.workload})
	defer e.flows.close(flow)
	pipe(&countedConn{Conn: conn, sent: &flow.sent}, conn, tunnel)
}

type egressKey struct {
	workspace, app, workload uuid.UUID
}

// egressFlow counts the bytes one response or connection sends its client.
// They are booked while it is open, into the quarter they are sent in: a
// long one outlives the quarters metering has already priced.
type egressFlow struct {
	key  egressKey
	sent atomic.Int64
	// booked is how much of sent a drain has returned; egressFlows.mu
	// guards it.
	booked int64
}

func (f *egressFlow) unbookedLocked() int64 {
	sent := f.sent.Load()
	unbooked := sent - f.booked
	f.booked = sent
	return unbooked
}

// countedConn adds the bytes written to the client to sent.
type countedConn struct {
	net.Conn
	sent *atomic.Int64
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.sent.Add(int64(n))
	return n, err //nolint:wrapcheck // io.Copy passes the connection's own error on.
}

type egressFlows struct {
	mu     sync.Mutex
	live   map[*egressFlow]struct{}
	closed map[egressKey]int64
}

func (f *egressFlows) open(key egressKey) *egressFlow {
	flow := &egressFlow{key: key}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.live == nil {
		f.live = map[*egressFlow]struct{}{}
	}
	f.live[flow] = struct{}{}
	return flow
}

func (f *egressFlows) close(flow *egressFlow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, flow)
	if sent := flow.unbookedLocked(); sent > 0 {
		if f.closed == nil {
			f.closed = map[egressKey]int64{}
		}
		f.closed[flow.key] += sent
	}
}

// drain returns the bytes sent since the last drain, by workload.
func (f *egressFlows) drain() map[egressKey]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.closed
	f.closed = nil
	if out == nil {
		out = map[egressKey]int64{}
	}
	for flow := range f.live {
		if sent := flow.unbookedLocked(); sent > 0 {
			out[flow.key] += sent
		}
	}
	return out
}

func (e *Edge) resolveTCP(ctx context.Context, id uuid.UUID, port int) (podTarget, error) {
	t, err := e.resolvePod(ctx, id, port)
	switch {
	case err == nil:
		if t.authorized() || t.spec.Pod == nil || t.spec.Pod.Tcp == nil || !*t.spec.Pod.Tcp {
			return podTarget{}, errNoRoute
		}
		return t, nil
	case !errors.Is(err, errNoRoute):
		return podTarget{}, err
	}
	pod, err := e.execution.PublishedPod(ctx, id)
	if errors.Is(err, execution.ErrNotFound) {
		return podTarget{}, errNoRoute
	}
	if err != nil {
		return podTarget{}, err
	}
	return podTarget{
		workspace: pod.Workspace, appID: pod.AppID, workload: pod.Workload, release: &pod.Release, port: port, spec: pod.Spec, accepting: pod.Accepting,
	}.exposing(execution.PodPorts(pod.Spec))
}

// TunnelProtocol is the Upgrade token the supervisor answers with a raw
// tunnel to SSH or a port.
const TunnelProtocol = "lazycloud-tunnel"

type tcpTargets struct {
	mu     sync.Mutex
	counts map[uuid.UUID]int
}

func (t *tcpTargets) take(id uuid.UUID) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts == nil {
		t.counts = map[uuid.UUID]int{}
	}
	if t.counts[id] >= maxTCPPerTarget {
		return false
	}
	t.counts[id]++
	return true
}

func (t *tcpTargets) give(id uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts[id]--; t.counts[id] <= 0 {
		delete(t.counts, id)
	}
}
