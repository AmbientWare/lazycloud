package traffic

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	maxPodConnections          = 4096
	maxWorkspacePodConnections = 256
	maxPodAdmissions           = 256
	maxPodDials                = 256
	podDialRate                = 50
	podDialBurst               = 100
	maxPodNonces               = 1 << 16

	podDialTimeout  = time.Second
	podAdmitTimeout = 5 * time.Second
	podPeerDownFor  = time.Minute
)

// The one byte a pod's host answers a ticket with.
const (
	PodAdmitted byte = iota
	PodRefused
	PodBusy
)

type podLink struct {
	program     *Program
	client      hostproto.HostDataClient
	certificate tls.Certificate
	admissions  chan struct{}
	nonces      podNonces
	admits      hostproto.Shares[uuid.UUID]
	stores      *storeReach

	mu   sync.Mutex
	down map[string]time.Time
}

// PodReach is the pod addresses a container may connect to.
type PodReach map[netip.Addr]struct{}

// PodsReached is what each container of networks reaches, by its id.
func PodsReached(networks *hostproto.InternalNetworks) map[string]PodReach {
	reached := map[string]PodReach{}
	for _, network := range networks.GetNetworks() {
		reach := PodReach{}
		for _, pod := range network.GetPods() {
			if address, err := netip.ParseAddr(pod.GetAddress()); err == nil && address.Is4() {
				reach[address] = struct{}{}
			}
		}
		for _, id := range network.GetContainerIds() {
			reached[id] = reach
		}
	}
	return reached
}

func newPodLink(p *Program, client hostproto.HostDataClient, certificate tls.Certificate) *podLink {
	return &podLink{
		program: p, client: client, certificate: certificate,
		admissions: make(chan struct{}, maxPodAdmissions),
		nonces:     podNonces{seen: map[[16]byte]struct{}{}},
		stores:     newStoreReach(p.log),
		down:       map[string]time.Time{},
	}
}

type taker struct {
	listener net.Listener
	conns    sync.WaitGroup
	done     chan struct{}
}

func (p *Program) take(ctx context.Context, listener net.Listener, handle func(net.Conn)) *taker {
	t := &taker{listener: listener, done: make(chan struct{})}
	p.work.Go(func() {
		defer close(t.done)
		stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
		defer stop()
		for {
			conn, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					p.log.Error("accepting pod connections failed", "error", err)
				}
				return
			}
			p.countOpen(1)
			t.conns.Go(func() {
				defer p.countOpen(-1)
				closeOnStop := context.AfterFunc(ctx, func() { _ = conn.Close() })
				defer closeOnStop()
				defer func() { _ = conn.Close() }()
				handle(conn)
			})
		}
	})
	return t
}

func (t *taker) finish() {
	_ = t.listener.Close()
	<-t.done
	t.conns.Wait()
}

func (p *podLink) takeRedirected(ctx context.Context, raw net.Conn) {
	conn, ok := raw.(*net.TCPConn)
	if !ok {
		return
	}
	if err := p.dial(ctx, conn); err != nil {
		p.program.log.Debug("a container's connection was not opened", "error", err)
	}
}

func (p *podLink) takePeer(ctx context.Context, raw net.Conn) {
	p.admit(ctx, tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{p.certificate}, MinVersion: tls.VersionTLS13}))
}

func (p *podLink) dial(ctx context.Context, conn *net.TCPConn) error {
	pod, err := originalDestination(conn)
	if err != nil {
		return fmt.Errorf("read the connection's destination: %w", err)
	}
	remote, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return errors.New("the connection has no TCP source")
	}
	source := remote.AddrPort().Addr().Unmap()
	if names, done, storage, err := p.program.admitForward(source, pod); storage {
		if err != nil {
			return err
		}
		defer done()
		return p.stores.forward(ctx, conn, pod, names)
	}
	container, done, err := p.program.admitDial(source, pod.Addr())
	if err != nil {
		return err
	}
	defer done()
	calling, cancel := context.WithCancel(ctx)
	defer cancel()
	call, err := p.client.ConnectPod(calling)
	if err != nil {
		return fmt.Errorf("open the pod connection: %w", err)
	}
	if err := call.Send(&hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_Connect{Connect: &hostproto.PodConnect{
		ContainerId: container, Address: pod.Addr().String(), Port: int32(pod.Port()),
	}}}); err != nil {
		return fmt.Errorf("ask for the pod: %w", err)
	}
	first, err := call.Recv()
	if err != nil {
		return fmt.Errorf("find the pod: %w", err)
	}
	route := first.GetRoute()
	if route == nil {
		return status.Error(codes.Internal, "the server answered without a route")
	}
	var target hostproto.Stream
	direct, release, err := p.direct(calling, route, int(pod.Port()))
	switch {
	case err != nil:
		return err
	case direct != nil:
		defer release()
		cancel()
		target = direct
	default:
		if err := call.Send(&hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_Relay{Relay: &hostproto.PodRelay{}}}); err != nil {
			return fmt.Errorf("ask for a relay: %w", err)
		}
		target = &relayedPod{call: call, cancel: cancel}
	}
	hostproto.Splice(ctx, conn, target)
	return nil
}

var (
	errPodNotHere      = errors.New("the pod's container does not run on this host")
	errPeerUnreachable = errors.New("the pod's host did not answer")
	errPeerBusy        = errors.New("the pod's host has no room for another connection of the workspace")
)

func (p *podLink) direct(ctx context.Context, route *hostproto.PodRoute, port int) (hostproto.Stream, func(), error) {
	conn, release, err := p.local(ctx, route.GetContainerId(), port)
	if err == nil {
		return conn, release, nil
	}
	if !errors.Is(err, errPodNotHere) {
		p.program.log.Debug("the pod's port did not open on this host", "container_id", route.GetContainerId(), "error", err)
		return nil, nil, nil
	}
	address := route.GetAddress()
	if address == "" {
		return nil, nil, nil
	}
	p.mu.Lock()
	down := time.Now().Before(p.down[address])
	p.mu.Unlock()
	if down {
		return nil, nil, nil
	}
	peer, err := p.dialPeer(ctx, route)
	if errors.Is(err, errPeerBusy) {
		return nil, nil, err
	}
	if err != nil {
		p.program.log.Debug("a pod's host was not reached directly", "address", address, "error", err)
		if errors.Is(err, errPeerUnreachable) && ctx.Err() == nil {
			now := time.Now()
			p.mu.Lock()
			maps.DeleteFunc(p.down, func(_ string, until time.Time) bool { return !now.Before(until) })
			p.down[address] = now.Add(podPeerDownFor)
			p.mu.Unlock()
		}
		return nil, nil, nil
	}
	return peer, func() {}, nil
}

func (p *podLink) dialPeer(ctx context.Context, route *hostproto.PodRoute) (*tls.Conn, error) {
	certificate, err := x509.ParseCertificate(route.GetCertificate())
	if err != nil {
		return nil, fmt.Errorf("read the certificate the server named for the pod's host: %w", err)
	}
	onlyThePeer := x509.NewCertPool()
	onlyThePeer.AddCert(certificate)
	dialCtx, cancel := context.WithTimeout(ctx, podDialTimeout)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", route.GetAddress())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPeerUnreachable, err)
	}
	conn := tls.Client(raw, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: onlyThePeer, ServerName: podCertificateName})
	_ = conn.SetDeadline(time.Now().Add(podAdmitTimeout))
	answer := make([]byte, 1)
	if err = conn.HandshakeContext(ctx); err == nil {
		if _, err = conn.Write(route.GetTicket()); err == nil {
			_, err = io.ReadFull(conn, answer)
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("present the pod ticket: %w", err)
	}
	switch answer[0] {
	case PodAdmitted:
		_ = conn.SetDeadline(time.Time{})
		return conn, nil
	case PodBusy:
		_ = conn.Close()
		return nil, errPeerBusy
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("%w: the pod's host refused it", hostproto.ErrPodTicket)
	}
}

func (p *podLink) admit(ctx context.Context, conn *tls.Conn) {
	select {
	case p.admissions <- struct{}{}:
	default:
		return
	}
	_ = conn.SetDeadline(time.Now().Add(podAdmitTimeout))
	raw := make([]byte, hostproto.PodTicketSize)
	_, err := io.ReadFull(conn, raw)
	<-p.admissions
	if err != nil {
		return
	}
	pod, release, err := p.admitted(ctx, raw)
	switch {
	case errors.Is(err, errPeerBusy):
		_, _ = conn.Write([]byte{PodBusy})
		return
	case errors.Is(err, hostproto.ErrPodTicketExpired):
		p.program.log.Warn("refused a pod connection whose ticket expired; this host's clock may run ahead", "peer", conn.RemoteAddr().String())
	case err != nil:
		p.program.log.Debug("refused a pod connection", "error", err)
	}
	if err != nil {
		_, _ = conn.Write([]byte{PodRefused})
		return
	}
	defer release()
	defer func() { _ = pod.Close() }()
	if _, err := conn.Write([]byte{PodAdmitted}); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	hostproto.Splice(ctx, conn, pod)
}

func (p *podLink) admitted(ctx context.Context, raw []byte) (*hostproto.BufferedConn, func(), error) {
	key := p.program.ticketKey()
	now := time.Now()
	ticket, err := hostproto.OpenPodTicket(key, raw, now)
	if err != nil {
		return nil, nil, err
	}
	if err := p.nonces.admit(ticket.Nonce, ticket.Expires, now); err != nil {
		return nil, nil, err
	}
	if !p.admits.Take(ticket.Workspace, maxPodConnections, maxWorkspacePodConnections) {
		return nil, nil, errPeerBusy
	}
	leave := func() { p.admits.Give(ticket.Workspace) }
	conn, release, err := p.local(ctx, ticket.Container.String(), int(ticket.Port))
	if err != nil {
		leave()
		return nil, nil, err
	}
	return conn, func() {
		release()
		leave()
	}, nil
}

func (p *podLink) local(ctx context.Context, container string, port int) (*hostproto.BufferedConn, func(), error) {
	c := p.program.lookup(container)
	if c == nil {
		return nil, nil, errPodNotHere
	}
	conn, err := dialPort(ctx, p.program.supervisorDial(c, ControlSocket), port)
	if err != nil {
		return nil, nil, err
	}
	return conn, p.program.use(c), nil
}

type podNonces struct {
	mu          sync.Mutex
	seen        map[[16]byte]struct{}
	oldestFirst []podNonce
}

type podNonce struct {
	nonce   [16]byte
	expires time.Time
}

func (n *podNonces) admit(nonce [16]byte, expires, now time.Time) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for len(n.oldestFirst) > 0 && !now.Before(n.oldestFirst[0].expires) {
		delete(n.seen, n.oldestFirst[0].nonce)
		n.oldestFirst = n.oldestFirst[1:]
	}
	if _, used := n.seen[nonce]; used {
		return fmt.Errorf("%w: it was already used", hostproto.ErrPodTicket)
	}
	if len(n.seen) >= maxPodNonces {
		return errPeerBusy
	}
	n.seen[nonce] = struct{}{}
	n.oldestFirst = append(n.oldestFirst, podNonce{nonce: nonce, expires: expires})
	return nil
}

func originalDestination(conn *net.TCPConn) (netip.AddrPort, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("reach the socket: %w", err)
	}
	var address *unix.IPv6Mreq
	var failure error
	if err := raw.Control(func(fd uintptr) {
		// The kernel answers with a sockaddr_in, which fits this option's
		// buffer: port at bytes 2-3 and address at bytes 4-7.
		address, failure = unix.GetsockoptIPv6Mreq(int(fd), unix.SOL_IP, unix.SO_ORIGINAL_DST)
	}); err != nil {
		return netip.AddrPort{}, fmt.Errorf("reach the socket: %w", err)
	}
	if failure != nil {
		return netip.AddrPort{}, fmt.Errorf("read the original destination: %w", failure)
	}
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte(address.Multiaddr[4:8])), binary.BigEndian.Uint16(address.Multiaddr[2:4])), nil
}

type relayedPod struct {
	call    hostproto.HostData_ConnectPodClient
	cancel  context.CancelFunc
	pending []byte
}

func (r *relayedPod) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		msg, err := r.call.Recv()
		if err != nil {
			return 0, err
		}
		if msg.GetEnd() != nil {
			return 0, io.EOF
		}
		r.pending = msg.GetData()
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *relayedPod) Write(p []byte) (int, error) {
	if err := r.call.Send(&hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_Data{Data: p}}); err != nil {
		return 0, fmt.Errorf("send to the pod: %w", err)
	}
	return len(p), nil
}

func (r *relayedPod) CloseWrite() error {
	if err := r.call.Send(&hostproto.PodConnectUp{Body: &hostproto.PodConnectUp_End{End: &hostproto.End{}}}); err != nil {
		return fmt.Errorf("end the pod's stream: %w", err)
	}
	return nil
}

func (r *relayedPod) Close() error {
	r.cancel()
	return nil
}
