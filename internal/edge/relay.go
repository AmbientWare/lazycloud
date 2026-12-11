package edge

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const (
	edgeTTL        = 30 * time.Second
	edgeRenew      = 10 * time.Second
	peerTTL        = 2 * time.Second
	relayCloseWait = 30 * time.Second

	hostMetadata = "lazycloud-host"
)

type forwardStream interface {
	Send(*hostproto.ForwardDown) error
	Recv() (*hostproto.ForwardUp, error)
	Context() context.Context
}

type relaying struct {
	address string
	token   string
	mu      sync.Mutex
	peers   map[string]*grpc.ClientConn
	links   map[uuid.UUID]peerLink
	tokens  map[uuid.UUID]peerToken
	// lead is the lead edge as last read from PostgreSQL; nil before the
	// first read.
	lead *edgePeer
}

type peerToken struct {
	digest  []byte
	expires time.Time
}

type peerLink struct {
	address string
	at      time.Time
}

func newRelaying(address string) (*relaying, error) {
	token, err := identity.RandomSecret(32)
	if err != nil {
		return nil, fmt.Errorf("make relay token: %w", err)
	}
	return &relaying{
		address: address, token: token,
		peers: map[string]*grpc.ClientConn{}, links: map[uuid.UUID]peerLink{}, tokens: map[uuid.UUID]peerToken{},
	}, nil
}

func (e *Edge) registerOnce(ctx context.Context) error {
	digest := sha256.Sum256([]byte(e.relay.token))
	if err := e.queries.RegisterEdge(ctx, RegisterEdgeParams{
		ID: e.id, RelayAddress: e.relay.address, TokenSha256: digest[:], ExpiresAt: time.Now().Add(edgeTTL),
	}); err != nil {
		return fmt.Errorf("register the edge: %w", err)
	}
	return nil
}

func (e *Edge) register(ctx context.Context) {
	renew := func() {
		if err := e.registerOnce(ctx); err != nil {
			if ctx.Err() == nil {
				e.logger.WarnContext(ctx, "renew the edge registration", "error", err)
			}
			return
		}
		if hosts := e.hosts.listening(); len(hosts) > 0 {
			if err := e.queries.LinkHosts(ctx, LinkHostsParams{EdgeID: e.id, HostIds: hosts}); err != nil && ctx.Err() == nil {
				e.logger.WarnContext(ctx, "restate the hosts' data connections", "error", err)
			}
		}
		if err := e.queries.ForgetExpiredEdges(ctx); err != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "forget expired edges", "error", err)
		}
		// After the expired edges are gone, so an expired lead is replaced
		// in this pass.
		if _, err := e.readLead(ctx); err != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "read the lead edge", "error", err)
		}
	}
	ticker := time.NewTicker(edgeRenew)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = e.queries.ForgetEdge(context.WithoutCancel(ctx), e.id)
			e.relay.closePeers()
			return
		case <-ticker.C:
			renew()
		}
	}
}

func (r *relaying) closePeers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for address, conn := range r.peers {
		_ = conn.Close()
		delete(r.peers, address)
	}
}

func (e *Edge) linkHost(ctx context.Context, host uuid.UUID) {
	if err := e.queries.LinkHosts(ctx, LinkHostsParams{EdgeID: e.id, HostIds: []uuid.UUID{host}}); err != nil && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "record the host's data connection", "host_id", host, "error", err)
	}
}

func (e *Edge) unlinkHost(ctx context.Context, host uuid.UUID) {
	if err := e.queries.UnlinkHost(context.WithoutCancel(ctx), UnlinkHostParams{HostID: host, EdgeID: e.id}); err != nil {
		e.logger.WarnContext(ctx, "forget the host's data connection", "host_id", host, "error", err)
	}
}

func (e *Edge) stream(ctx context.Context, host uuid.UUID) (*parkedStream, error) {
	if !e.hosts.connected(host) {
		peer, err := e.peerFor(ctx, host)
		if err != nil {
			return nil, err
		}
		if peer != "" {
			return e.relayTo(ctx, peer, host)
		}
	}
	return e.hosts.take(ctx, host)
}

func (e *Edge) peerFor(ctx context.Context, host uuid.UUID) (string, error) {
	r := e.relay
	now := time.Now()
	r.mu.Lock()
	link, known := r.links[host]
	r.mu.Unlock()
	if known && now.Sub(link.at) < peerTTL {
		return link.address, nil
	}
	row, err := e.queries.HostEdge(ctx, host)
	address := ""
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return "", fmt.Errorf("read the host's edge: %w", err)
	case row.ID != e.id:
		address = row.RelayAddress
	}
	r.mu.Lock()
	putCapped(r.links, host, peerLink{address: address, at: now}, maxCachedReleases)
	r.mu.Unlock()
	return address, nil
}

func (e *Edge) forgetPeer(host uuid.UUID) {
	e.relay.mu.Lock()
	delete(e.relay.links, host)
	e.relay.mu.Unlock()
}

func (r *relaying) inClusterConn(address string) (*grpc.ClientConn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.peers[address]; c != nil {
		return c, nil
	}
	plaintextInCluster := grpc.WithTransportCredentials(insecure.NewCredentials())
	c, err := grpc.NewClient(address, plaintextInCluster)
	if err != nil {
		return nil, fmt.Errorf("dial edge %s: %w", address, err)
	}
	r.peers[address] = c
	return c, nil
}

func (e *Edge) relayTo(ctx context.Context, address string, host uuid.UUID) (*parkedStream, error) {
	conn, err := e.relay.inClusterConn(address)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	streamCtx = metadata.AppendToOutgoingContext(e.asEdge(streamCtx), hostMetadata, host.String())
	stream, err := hostproto.NewEdgeRelayClient(conn).Forward(streamCtx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("relay to edge %s: %w", address, err)
	}
	relayed := &relayedStream{BidiStreamingClient: stream}
	p := &parkedStream{stream: relayed, done: make(chan struct{}), relayed: true}
	p.onFinish = func(err error) {
		if err != nil {
			cancel()
			return
		}
		go func() {
			defer cancel()
			timer := time.AfterFunc(relayCloseWait, cancel)
			defer timer.Stop()
			relayed.closeSend()
			for {
				if _, err := stream.Recv(); err != nil {
					return
				}
			}
		}()
	}
	return p, nil
}

func (e *Edge) asEdge(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+e.id.String()+":"+e.relay.token)
}

// gRPC forbids Send concurrent with CloseSend, so relayedStream serializes
// them; a Send after the half-close fails.
type relayedStream struct {
	grpc.BidiStreamingClient[hostproto.ForwardDown, hostproto.ForwardUp]
	mu     sync.Mutex
	closed bool
}

func (s *relayedStream) Send(msg *hostproto.ForwardDown) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	return s.BidiStreamingClient.Send(msg)
}

func (s *relayedStream) closeSend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	_ = s.CloseSend()
}

// RelayServer serves EdgeRelay for other edges.
type RelayServer struct {
	hostproto.UnimplementedEdgeRelayServer
	edge *Edge
}

// RelayServer returns the EdgeRelay service, for the relay listener.
func (e *Edge) RelayServer() *RelayServer { return &RelayServer{edge: e} }

func (s *RelayServer) authenticate(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	unauthenticated := status.Error(codes.Unauthenticated, "an edge token is required")
	values := md.Get("authorization")
	if len(values) != 1 {
		return unauthenticated
	}
	credential, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok {
		return unauthenticated
	}
	rawID, token, ok := strings.Cut(credential, ":")
	caller, err := uuid.Parse(rawID)
	if !ok || err != nil {
		return unauthenticated
	}
	r := s.edge.relay
	r.mu.Lock()
	cached, known := r.tokens[caller]
	r.mu.Unlock()
	if !known || time.Now().After(cached.expires) {
		row, err := s.edge.queries.EdgeToken(ctx, caller)
		if errors.Is(err, pgx.ErrNoRows) {
			return unauthenticated
		}
		if err != nil {
			return status.Error(codes.Internal, "read the edge's registration")
		}
		cached = peerToken{digest: row.TokenSha256, expires: row.ExpiresAt}
		r.mu.Lock()
		putCapped(r.tokens, caller, cached, maxCachedReleases)
		r.mu.Unlock()
	}
	sum := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(sum[:], cached.digest) != 1 {
		return unauthenticated
	}
	return nil
}

func relayedHost(ctx context.Context) (uuid.UUID, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	hosts := md.Get(hostMetadata)
	if len(hosts) != 1 {
		return uuid.Nil, status.Error(codes.InvalidArgument, "the relay names no host")
	}
	host, err := uuid.Parse(hosts[0])
	if err != nil {
		return uuid.Nil, status.Error(codes.InvalidArgument, "the relay's host is not a UUID")
	}
	return host, nil
}

// Forward pipes another edge's request stream to one of this edge's parked
// streams of the host, until either side ends.
func (s *RelayServer) Forward(stream hostproto.EdgeRelay_ForwardServer) error {
	ctx := stream.Context()
	if err := s.authenticate(ctx); err != nil {
		return err
	}
	host, err := relayedHost(ctx)
	if err != nil {
		return err
	}
	if !s.edge.hosts.connected(host) {
		return status.Error(codes.Unavailable, "this edge does not hold the host's data connection")
	}
	p, err := s.edge.hosts.take(ctx, host)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	toAgent := make(chan struct{})
	go func() { // waited for below
		defer close(toAgent)
		for {
			msg, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				p.finish(nil)
				return
			}
			if err != nil {
				p.finish(status.Error(codes.Canceled, "the relaying edge's client left"))
				return
			}
			if p.stream.Send(msg) != nil {
				return
			}
		}
	}()
	stop := context.AfterFunc(ctx, func() { p.finish(status.Error(codes.Canceled, "the relaying edge left")) })
	defer stop()
	var agentErr error
	for {
		up, err := p.stream.Recv()
		if err != nil {
			agentErr = err
			break
		}
		if stream.Send(up) != nil {
			p.finish(status.Error(codes.Canceled, "the relaying edge left"))
			break
		}
	}
	select {
	case <-toAgent:
		return nil
	default:
	}
	p.finish(status.Error(codes.Unavailable, "the host's stream ended"))
	if s, ok := status.FromError(agentErr); ok && agentErr != nil && !errors.Is(agentErr, io.EOF) {
		return s.Err()
	}
	return status.Error(codes.Unavailable, "the host's stream ended")
}
