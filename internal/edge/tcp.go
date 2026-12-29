package edge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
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
	return tcpLabel(id, port) + "." + a.host
}

// ValkeyUser is user under the label of Host, so a Valkey client that sends
// no server name, such as redis-cli, still names its target as it signs in.
func (a TCPAddress) ValkeyUser(id uuid.UUID, port int, user string) string {
	return tcpLabel(id, port) + "." + user
}

func tcpLabel(id uuid.UUID, port int) string {
	return id.String() + "-" + strconv.Itoa(port)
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

// ServeTCP relays TLS connections on listener to TCP pods. Closing listener
// ends it once the open connections end; ending ctx ends those too.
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
	reader := bufio.NewReader(conn)
	var signIn *valkeySignIn
	sni := strings.ToLower(conn.ConnectionState().ServerName)
	label, ok := strings.CutSuffix(sni, "."+e.tcp.host)
	if sni == "" {
		if signIn, err = readValkeySignIn(conn, reader); err != nil {
			return
		}
		label, ok = signIn.label, signIn.label != ""
	}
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
	t, err := resolved(ctx, func(ctx context.Context) (podTarget, error) { return e.resolveTCP(ctx, id, port) })
	if err != nil {
		return
	}
	valkey := t.spec.Pod != nil && t.spec.Pod.Database != nil && t.spec.Pod.Database.Engine == apitypes.Valkey
	if signIn != nil && !valkey {
		return
	}
	if signIn == nil && valkey {
		if signIn, err = readValkeySignIn(conn, reader); err != nil {
			return
		}
	}
	var in io.Reader = reader
	if signIn != nil {
		in = io.MultiReader(bytes.NewReader(signIn.command(label)), reader)
	}
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	container, host, err := e.podContainer(connCtx, &t, time.Now().Add(podConnectTimeout))
	if err != nil {
		e.logger.InfoContext(ctx, "tcp connection found no container", "sni", sni, "error", err)
		return
	}
	defer e.holds.hold(uuid.UUID(container))()
	tunnel, err := e.portTunnel(connCtx, host, uuid.UUID(container), port)
	if err != nil {
		return
	}
	flow := e.OpenFlow(t.workspace, t.appID, t.workload)
	defer flow.Close()
	pipe(ctx, &countedConn{Conn: conn, flow: flow}, raw, in, tunnel)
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
		workspace: pod.Workspace, appID: pod.AppID, workload: pod.Workload, release: &pod.Release, port: port, spec: pod.Spec, refusal: pod.Refusal,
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

const maxValkeySignIn = 4096

var errNotRESP = errors.New("the first valkey command is not RESP")

type valkeySignIn struct {
	args  [][]byte
	user  int
	label string
}

func readValkeySignIn(conn net.Conn, reader *bufio.Reader) (*valkeySignIn, error) {
	if err := conn.SetReadDeadline(time.Now().Add(tcpHandshakeTimeout)); err != nil {
		return nil, fmt.Errorf("bound the first valkey command: %w", err)
	}
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	in := &valkeySignIn{user: -1}
	head, err := reader.Peek(1)
	if err != nil {
		return nil, fmt.Errorf("read the first valkey command: %w", err)
	}
	if head[0] != '*' {
		return in, nil
	}
	budget := maxValkeySignIn
	count, err := readRESPLength(reader, '*', &budget)
	if err != nil {
		return nil, err
	}
	in.args = make([][]byte, count)
	for n := range in.args {
		size, err := readRESPLength(reader, '$', &budget)
		if err != nil {
			return nil, err
		}
		if budget -= size + 2; budget < 0 {
			return nil, errNotRESP
		}
		arg := make([]byte, size+2)
		if _, err := io.ReadFull(reader, arg); err != nil {
			return nil, fmt.Errorf("read the first valkey command: %w", err)
		}
		if !bytes.HasSuffix(arg, []byte("\r\n")) {
			return nil, errNotRESP
		}
		in.args[n] = arg[:size]
	}
	switch {
	case count == 3 && strings.EqualFold(string(in.args[0]), "auth"):
		in.user = 1
	case count >= 5 && strings.EqualFold(string(in.args[0]), "hello") && strings.EqualFold(string(in.args[2]), "auth"):
		in.user = 3
	}
	if in.user >= 0 {
		if label, _, ok := strings.Cut(string(in.args[in.user]), "."); ok {
			in.label = label
		}
	}
	return in, nil
}

func readRESPLength(reader *bufio.Reader, kind byte, budget *int) (int, error) {
	line, err := reader.ReadSlice('\n')
	if *budget -= len(line); err != nil || *budget < 0 || len(line) < 4 || line[0] != kind || line[len(line)-2] != '\r' {
		return 0, errNotRESP
	}
	n, err := strconv.Atoi(string(line[1 : len(line)-2]))
	if err != nil || n < 0 || n > maxValkeySignIn {
		return 0, errNotRESP
	}
	return n, nil
}

func (in *valkeySignIn) command(label string) []byte {
	if in.args == nil {
		return nil
	}
	args := in.args
	if in.user >= 0 && in.label == label {
		args = slices.Clone(args)
		args[in.user] = args[in.user][len(label)+1:]
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&out, "$%d\r\n%s\r\n", len(arg), arg)
	}
	return out.Bytes()
}
