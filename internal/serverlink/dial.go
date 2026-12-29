// Package serverlink connects a host's programs to the control plane: the
// agent and the traffic program dial the server the same way, notice when the
// machine slept and reconnect.
package serverlink

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// MaxMessageBytes bounds one message to or from the server.
const MaxMessageBytes = 512 << 20

const (
	minReconnectBackoff = 250 * time.Millisecond
	maxReconnectBackoff = 10 * time.Second
	stableConnection    = time.Minute
)

// ErrPlaintextRemote refuses a plaintext connection to a server that is not
// on this host: host tokens and workload data would cross the network in
// the clear.
var ErrPlaintextRemote = errors.New("plaintext is only allowed to a loopback server; use TLS")

// Server is the control plane as a host dials it.
type Server struct {
	// Address is host:port. It is dialed with TLS and its certificate
	// verified against the system roots and CA, a PEM bundle, when set.
	// Plaintext dials without TLS and is accepted only for a loopback server.
	Address   string
	CA        string
	Plaintext bool
}

func (s Server) transport() (credentials.TransportCredentials, error) {
	if s.Plaintext {
		if !hostproto.LoopbackAddress(s.Address) {
			return nil, fmt.Errorf("server %s: %w", s.Address, ErrPlaintextRemote)
		}
		return insecure.NewCredentials(), nil
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if s.CA != "" {
		pem, err := os.ReadFile(s.CA)
		if err != nil {
			return nil, fmt.Errorf("read server CA bundle: %w", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("server CA bundle %s holds no certificate", s.CA)
		}
	}
	return credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}), nil
}

type hostToken string

func (t hostToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(t)}, nil
}

func (hostToken) RequireTransportSecurity() bool { return false }

// Dial opens a connection that carries token, or none when it is empty.
// tracing may be nil.
func (s Server) Dial(token string, tracing *telemetry.Telemetry, extra ...grpc.DialOption) (*grpc.ClientConn, error) {
	transport, err := s.transport()
	if err != nil {
		return nil, err
	}
	options := []grpc.DialOption{
		grpc.WithTransportCredentials(transport),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxMessageBytes), grpc.MaxCallSendMsgSize(MaxMessageBytes)),
	}
	if tracing != nil {
		options = append(options, tracing.GRPCDialOption())
	}
	if token != "" {
		options = append(options, grpc.WithPerRPCCredentials(hostToken(token)))
	}
	conn, err := grpc.NewClient(s.Address, append(options, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("dial server %s: %w", s.Address, err)
	}
	return conn, nil
}

// Conns are the connections to the server that one program holds.
type Conns struct {
	server  Server
	token   string
	tracing *telemetry.Telemetry
	sockets sockets
	conns   []*grpc.ClientConn
}

// NewConns holds connections that carry token. tracing may be nil.
func NewConns(server Server, token string, tracing *telemetry.Telemetry) *Conns {
	return &Conns{server: server, token: token, tracing: tracing, sockets: sockets{open: map[*socket]struct{}{}}}
}

// Dial adds a connection. The program dials every one before it calls Redial.
func (c *Conns) Dial() (*grpc.ClientConn, error) {
	conn, err := c.server.Dial(c.token, c.tracing, grpc.WithContextDialer(c.sockets.dial))
	if err != nil {
		return nil, err
	}
	c.conns = append(c.conns, conn)
	return conn, nil
}

// Close closes every connection.
func (c *Conns) Close() {
	for _, conn := range c.conns {
		_ = conn.Close()
	}
}

// Redial replaces every connection's socket, as after the machine slept.
func (c *Conns) Redial(ctx context.Context) {
	ready := make([]bool, len(c.conns))
	for i, conn := range c.conns {
		ready[i] = conn.GetState() == connectivity.Ready
	}
	c.sockets.closeAll()
	// gRPC sees a closed socket only once its reader fails; a call opened
	// before then is sent down the closed connection and fails again.
	for i, conn := range c.conns {
		if ready[i] {
			conn.WaitForStateChange(ctx, connectivity.Ready)
		}
		conn.ResetConnectBackoff()
	}
}

// sockets are what lies under the server connections. After a sleep their
// peers have dropped them, and TCP would take minutes to notice; closing them
// makes gRPC dial again at once.
type sockets struct {
	dialer net.Dialer
	mu     sync.Mutex
	open   map[*socket]struct{}
}

func (s *sockets) dial(ctx context.Context, address string) (net.Conn, error) {
	conn, err := s.dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", address, err)
	}
	held := &socket{Conn: conn, owner: s}
	s.mu.Lock()
	s.open[held] = struct{}{}
	s.mu.Unlock()
	return held, nil
}

func (s *sockets) closeAll() {
	s.mu.Lock()
	open := slices.Collect(maps.Keys(s.open))
	s.mu.Unlock()
	for _, conn := range open {
		_ = conn.Close()
	}
}

type socket struct {
	net.Conn
	owner *sockets
}

func (c *socket) Close() error {
	c.owner.mu.Lock()
	delete(c.owner.open, c)
	c.owner.mu.Unlock()
	return c.Conn.Close()
}

// Reconnect calls connect again each time it returns, with backoff that now
// cuts short, until ctx ends or connect returns an error that is final, which
// it returns.
func Reconnect(ctx context.Context, log *slog.Logger, what string, now <-chan struct{}, final error, connect func(context.Context) error) error {
	retry := hostproto.NewBackoff(minReconnectBackoff, maxReconnectBackoff)
	for ctx.Err() == nil {
		began := time.Now()
		err := connect(ctx)
		if final != nil && errors.Is(err, final) {
			return err
		}
		if ctx.Err() == nil {
			waitToReconnect(ctx, log, what, err, time.Since(began), now, &retry)
		}
	}
	return nil
}

func waitToReconnect(ctx context.Context, log *slog.Logger, what string, ended error, lasted time.Duration, now <-chan struct{}, retry *hostproto.Backoff) {
	if lasted > stableConnection {
		retry.Reset()
	}
	delay := retry.Next()
	log.Warn(what+" ended", "error", ended, "retry_in", delay)
	wait := time.NewTimer(delay/2 + rand.N(delay/2+1)) //nolint:gosec // jitter needs no cryptographic randomness
	defer wait.Stop()
	select {
	case <-ctx.Done():
	case <-now:
		retry.Reset()
	case <-wait.C:
	}
}
