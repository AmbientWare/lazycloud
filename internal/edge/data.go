package edge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const streamWait = 10 * time.Second

const maxIdleStreams = 256

type hostStreams struct {
	mu     sync.Mutex
	hosts  map[uuid.UUID]*hostPool
	closed bool
	shut   chan struct{}
}

type hostPool struct {
	idle    []*parkedStream
	waiting int
	opened  chan struct{}
	// listens are the host's open ones, the newest last.
	listens []*hostListen
}

type hostListen struct {
	id         string
	demand     chan int32
	heldBodies admission
}

func (p *hostPool) newest() *hostListen {
	if len(p.listens) == 0 {
		return nil
	}
	return p.listens[len(p.listens)-1]
}

// listen is the open one named id, or the newest for a host that names none.
func (p *hostPool) listen(id string) *hostListen {
	if id == "" {
		return p.newest()
	}
	for _, l := range p.listens {
		if l.id == id {
			return l
		}
	}
	return nil
}

type parkedStream struct {
	stream     forwardStream
	listen     string
	done       chan struct{}
	err        error
	once       sync.Once
	onFinish   func(error)
	heldBodies admission
}

type admission bool

const (
	admitsHeldBodies  admission = true
	takesBodyWithHead admission = false
)

func (p *parkedStream) sendData(data []byte) (int, error) {
	for start := 0; start < len(data); start += hostproto.ForwardChunk {
		chunk := bytes.Clone(data[start:min(start+hostproto.ForwardChunk, len(data))])
		if err := p.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: chunk}}); err != nil {
			return start, fmt.Errorf("send data: %w", err)
		}
	}
	return len(data), nil
}

func (p *parkedStream) finish(err error) {
	p.once.Do(func() {
		p.err = err
		close(p.done)
		if p.onFinish != nil {
			p.onFinish(err)
		}
	})
}

func (h *hostStreams) listening() (hosts []uuid.UUID, admits []bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, pool := range h.hosts {
		if l := pool.newest(); l != nil {
			hosts, admits = append(hosts, id), append(admits, bool(l.heldBodies))
		}
	}
	return hosts, admits
}

func (h *hostStreams) listens(host uuid.UUID) (admits, listens bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.poolLocked(host).newest()
	return l != nil && bool(l.heldBodies), l != nil
}

func (h *hostStreams) connected(host uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	pool := h.hosts[host]
	return !h.closed && pool != nil && (len(pool.listens) > 0 || len(pool.idle) > 0)
}

func (h *hostStreams) poolLocked(host uuid.UUID) *hostPool {
	p := h.hosts[host]
	if p == nil {
		p = &hostPool{opened: make(chan struct{})}
		h.hosts[host] = p
	}
	return p
}

// Server implements hostproto.HostDataServer on the host connection's gRPC
// server, whose interceptors authenticate the host.
type Server struct {
	hostproto.UnimplementedHostDataServer
	edge   *Edge
	hostOf func(context.Context) (compute.HostID, bool)
}

// DataServer returns the HostData service for hosts. hostOf names the host
// the connection's interceptors authenticated.
func (e *Edge) DataServer(hostOf func(context.Context) (compute.HostID, bool)) *Server {
	return &Server{edge: e, hostOf: hostOf}
}

func (s *Server) host(ctx context.Context) (uuid.UUID, error) {
	h, ok := s.hostOf(ctx)
	if !ok {
		return uuid.Nil, status.Error(codes.Unauthenticated, "a host token is required")
	}
	return uuid.UUID(h), nil
}

// Listen tells the host when the edge needs more idle streams.
func (s *Server) Listen(req *hostproto.ListenRequest, stream grpc.ServerStreamingServer[hostproto.ListenEvent]) error {
	id, err := s.host(stream.Context())
	if err != nil {
		return err
	}
	h := &s.edge.hosts
	l := &hostListen{id: req.GetId(), demand: make(chan int32, 1), heldBodies: admission(req.GetAdmits())}
	h.mu.Lock()
	pool := h.poolLocked(id)
	pool.listens = append(pool.listens, l)
	h.mu.Unlock()
	s.edge.linkHost(stream.Context(), id, req.GetAdmits())
	defer func() {
		if h.endListen(id, l) {
			s.edge.unlinkHost(stream.Context(), id)
		}
	}()
	if err := stream.SendHeader(nil); err != nil {
		return fmt.Errorf("confirm the registration: %w", err)
	}
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-h.shut:
			return status.Error(codes.Unavailable, "the server is shutting down")
		case n := <-l.demand:
			if err := stream.Send(&hostproto.ListenEvent{Streams: n}); err != nil {
				return fmt.Errorf("send demand: %w", err)
			}
		}
	}
}

// endListen ends the idle streams of l, and reports whether the host has no
// other open.
func (h *hostStreams) endListen(host uuid.UUID, l *hostListen) (last bool) {
	h.mu.Lock()
	pool := h.poolLocked(host)
	pool.listens = slices.DeleteFunc(pool.listens, func(open *hostListen) bool { return open == l })
	var ended []*parkedStream
	pool.idle = slices.DeleteFunc(pool.idle, func(p *parkedStream) bool {
		its := l.id != "" && p.listen == l.id
		if its {
			ended = append(ended, p)
		}
		return its
	})
	last = len(pool.listens) == 0
	h.mu.Unlock()
	for _, p := range ended {
		p.finish(nil)
	}
	return last
}

// Forward parks the host's stream until a request takes it, then ends the
// RPC when the request is over.
func (s *Server) Forward(stream grpc.BidiStreamingServer[hostproto.ForwardUp, hostproto.ForwardDown]) error {
	id, err := s.host(stream.Context())
	if err != nil {
		return err
	}
	h := &s.edge.hosts
	p := &parkedStream{stream: stream, listen: listenOf(stream.Context()), done: make(chan struct{})}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return status.Error(codes.Unavailable, "the server is shutting down")
	}
	pool := h.poolLocked(id)
	if p.listen != "" && pool.listen(p.listen) == nil || len(pool.idle) >= maxIdleStreams {
		h.mu.Unlock()
		return nil
	}
	pool.idle = append(pool.idle, p)
	close(pool.opened)
	pool.opened = make(chan struct{})
	h.mu.Unlock()
	select {
	case <-p.done:
		return p.err
	case <-stream.Context().Done():
	}
	h.mu.Lock()
	for n, idle := range pool.idle {
		if idle == p {
			pool.idle = append(pool.idle[:n], pool.idle[n+1:]...)
			h.mu.Unlock()
			return nil
		}
	}
	h.mu.Unlock()
	<-p.done
	return p.err
}

func listenOf(ctx context.Context) string {
	if named := metadata.ValueFromIncomingContext(ctx, hostproto.ListenMetadata); len(named) > 0 {
		return named[0]
	}
	return ""
}

// Shutdown ends every idle stream and refuses new ones, so a graceful stop
// of the gRPC server only waits for requests in flight.
func (e *Edge) Shutdown() {
	h := &e.hosts
	h.mu.Lock()
	if !h.closed {
		close(h.shut)
	}
	h.closed = true
	var idle []*parkedStream
	for _, pool := range h.hosts {
		idle = append(idle, pool.idle...)
		pool.idle = nil
	}
	h.mu.Unlock()
	for _, p := range idle {
		p.finish(status.Error(codes.Unavailable, "the server is shutting down"))
	}
}

var errNoStream = errors.New("the container's host is not connected")

func (h *hostStreams) takeConnected(ctx context.Context, host uuid.UUID, deadline time.Time) (*parkedStream, error) {
	for h.connected(host) && time.Now().Before(deadline) {
		p, err := h.take(ctx, host, pick.Earlier(time.Now().Add(peerRetry), deadline))
		if !errors.Is(err, errNoStream) {
			return p, err
		}
	}
	return nil, errNoStream
}

func (h *hostStreams) take(ctx context.Context, host uuid.UUID, until time.Time) (*parkedStream, error) {
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	asked := false
	for {
		h.mu.Lock()
		pool := h.poolLocked(host)
		if n := len(pool.idle); n > 0 {
			p := pool.idle[n-1]
			pool.idle = pool.idle[:n-1]
			if l := pool.listen(p.listen); l != nil {
				p.heldBodies = l.heldBodies
			}
			if asked {
				pool.waiting--
				asked = false
			}
			h.mu.Unlock()
			if p.stream.Context().Err() != nil {
				p.finish(nil)
				continue
			}
			return p, nil
		}
		if !asked {
			pool.waiting++
			asked = true
		}
		opened := pool.opened
		if l := pool.newest(); l != nil {
			select {
			case l.demand <- arith.ClampInt32(min(pool.waiting, maxIdleStreams)):
			default:
			}
		}
		h.mu.Unlock()
		select {
		case <-opened:
		case <-timer.C:
			h.release(host)
			return nil, errNoStream
		case <-ctx.Done():
			h.release(host)
			return nil, fmt.Errorf("wait for a stream: %w", ctx.Err())
		}
	}
}

func (h *hostStreams) release(host uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pool := h.hosts[host]; pool != nil && pool.waiting > 0 {
		pool.waiting--
	}
}
