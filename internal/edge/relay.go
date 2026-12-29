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
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	edgeTTL        = 30 * time.Second
	edgeRenew      = 10 * time.Second
	peerTTL        = 2 * time.Second
	peerRetry      = 200 * time.Millisecond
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
}

type peerToken struct {
	digest  []byte
	expires time.Time
}

type peerLink struct {
	address    string
	heldBodies admission
	until      time.Time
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

func (e *Edge) renew(ctx context.Context) {
	if err := e.registerOnce(ctx); err != nil {
		if ctx.Err() == nil {
			e.logger.WarnContext(ctx, "renew the edge registration", "error", err)
		}
		return
	}
	e.restateLinks(ctx)
	if err := e.queries.ForgetExpiredEdges(ctx); err != nil && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "forget expired edges", "error", err)
	}
}

func (e *Edge) restateLinks(ctx context.Context) {
	listening := e.hosts.listening()
	if len(listening) == 0 {
		return
	}
	links := RestateHostLinksParams{EdgeID: e.id}
	for host, listen := range listening {
		links.HostIds, links.Admits = append(links.HostIds, host), append(links.Admits, bool(listen.heldBodies))
	}
	if err := e.queries.RestateHostLinks(ctx, links); err != nil && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "restate the hosts' data connections", "error", err)
	}
	for host, stated := range listening {
		if e.hosts.newestListen(host) != stated {
			e.recordLink(ctx, host)
		}
	}
}

func (e *Edge) register(ctx context.Context) {
	ticker := time.NewTicker(edgeRenew)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = e.queries.ForgetEdge(context.WithoutCancel(ctx), e.id)
			e.relay.closePeers()
			return
		case <-ticker.C:
			e.renew(ctx)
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

func (e *Edge) recordLink(ctx context.Context, host uuid.UUID) {
	ctx = context.WithoutCancel(ctx)
	for listen := e.hosts.newestListen(host); ; {
		var err error
		if listen != nil {
			err = e.queries.LinkHost(ctx, LinkHostParams{EdgeID: e.id, HostID: host, Admits: bool(listen.heldBodies)})
		} else {
			err = e.queries.UnlinkHost(ctx, UnlinkHostParams{HostID: host, EdgeID: e.id})
		}
		if err != nil {
			e.logger.WarnContext(ctx, "record the host's data connection", "host_id", host, "error", err)
		}
		recorded := listen
		if listen = e.hosts.newestListen(host); listen == recorded {
			return
		}
	}
}

func (e *Edge) stream(ctx context.Context, host uuid.UUID) (*parkedStream, error) {
	deadline := time.Now().Add(streamWait)
	for {
		p, err := e.hosts.takeConnected(ctx, host, deadline)
		if !errors.Is(err, errNoStream) || !time.Now().Before(deadline) {
			return p, err
		}
		peer, err := e.peerFor(ctx, host)
		if err != nil {
			return nil, err
		}
		if peer.address != "" {
			p, err := e.relayTo(ctx, peer, host, deadline)
			if status.Code(err) != codes.Unavailable {
				return p, err
			}
			peer = e.keepPeer(host, peerLink{})
		}
		p, err = e.hosts.take(ctx, host, pick.Earlier(peer.until, deadline))
		if !errors.Is(err, errNoStream) {
			return p, err
		}
	}
}

func (e *Edge) peerFor(ctx context.Context, host uuid.UUID) (peerLink, error) {
	r := e.relay
	r.mu.Lock()
	link, known := r.links[host]
	r.mu.Unlock()
	if known && time.Now().Before(link.until) {
		return link, nil
	}
	row, err := e.queries.OtherHostEdge(ctx, OtherHostEdgeParams{HostID: host, EdgeID: e.id})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return peerLink{}, fmt.Errorf("read the host's edge: %w", err)
	}
	return e.keepPeer(host, peerLink{address: row.RelayAddress, heldBodies: admission(row.Admits)}), nil
}

func (e *Edge) keepPeer(host uuid.UUID, link peerLink) peerLink {
	keep := peerTTL
	if link.address == "" {
		keep = peerRetry
	}
	link.until = time.Now().Add(keep)
	e.relay.mu.Lock()
	putCapped(e.relay.links, host, link, maxCachedReleases)
	e.relay.mu.Unlock()
	return link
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

func (e *Edge) relayTo(ctx context.Context, peer peerLink, host uuid.UUID, deadline time.Time) (*parkedStream, error) {
	address := peer.address
	conn, err := e.relay.inClusterConn(address)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	streamCtx = metadata.AppendToOutgoingContext(streamCtx,
		"authorization", "Bearer "+e.id.String()+":"+e.relay.token, hostMetadata, host.String())
	stream, err := hostproto.NewEdgeRelayClient(conn).Forward(streamCtx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("relay to edge %s: %w", address, err)
	}
	if err := awaitTaken(ctx, stream, cancel, deadline); err != nil {
		cancel()
		return nil, fmt.Errorf("relay to edge %s: %w", address, err)
	}
	relayed := &relayedStream{BidiStreamingClient: stream}
	p := &parkedStream{stream: relayed, done: make(chan struct{}), heldBodies: peer.heldBodies}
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

func awaitTaken(ctx context.Context, stream grpc.ClientStream, cancel context.CancelFunc, deadline time.Time) error {
	waiting, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	waited := context.AfterFunc(waiting, cancel)
	taken, err := stream.Header()
	switch {
	case !waited() && ctx.Err() != nil:
		return ctx.Err()
	case waiting.Err() != nil:
		return errNoStream
	case err == nil && taken == nil:
		err = stream.RecvMsg(&hostproto.ForwardUp{})
	}
	if err != nil {
		return fmt.Errorf("wait for it to take the request: %w", err)
	}
	return nil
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

func (s *RelayServer) authenticate(ctx context.Context) (uuid.UUID, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	unauthenticated := status.Error(codes.Unauthenticated, "an edge token is required")
	values := md.Get("authorization")
	if len(values) != 1 {
		return uuid.Nil, unauthenticated
	}
	credential, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok {
		return uuid.Nil, unauthenticated
	}
	rawID, token, ok := strings.Cut(credential, ":")
	caller, err := uuid.Parse(rawID)
	if !ok || err != nil {
		return uuid.Nil, unauthenticated
	}
	r := s.edge.relay
	r.mu.Lock()
	cached, known := r.tokens[caller]
	r.mu.Unlock()
	if !known || time.Now().After(cached.expires) {
		row, err := s.edge.queries.EdgeToken(ctx, caller)
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, unauthenticated
		}
		if err != nil {
			return uuid.Nil, status.Error(codes.Unavailable, "read the edge's registration")
		}
		cached = peerToken{digest: row.TokenSha256, expires: row.ExpiresAt}
		r.mu.Lock()
		putCapped(r.tokens, caller, cached, maxCachedReleases)
		r.mu.Unlock()
	}
	sum := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(sum[:], cached.digest) != 1 {
		return uuid.Nil, unauthenticated
	}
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
	host, err := s.authenticate(ctx)
	if err != nil {
		return err
	}
	p, err := s.edge.hosts.takeConnected(ctx, host, time.Now().Add(streamWait))
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	if err := stream.SendHeader(metadata.MD{}); err != nil {
		p.finish(status.Error(codes.Canceled, "the relaying edge left"))
		return fmt.Errorf("tell the relaying edge the host has its request: %w", err)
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
