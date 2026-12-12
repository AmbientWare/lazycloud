package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/client"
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

	podDialTimeout   = time.Second
	podAdmitTimeout  = 5 * time.Second
	podPeerDownFor   = time.Minute
	podUseInterval   = 10 * time.Second
	podNamesInterval = 10 * time.Second
	dockerBridge     = "bridge"
	podPeerName      = "pod-endpoint.lazycloud.internal"

	podAdmitted = 0
	podRefused  = 1
	podBusy     = 2
)

type podEndpoint struct {
	a           *Agent
	client      hostproto.HostDataClient
	certificate tls.Certificate
	admissions  chan struct{}
	filter      *bridgeFilter
	adoptedHeld chan struct{}
	adopting    sync.WaitGroup
	removed     atomic.Bool
	dialing     atomic.Bool
	attaches    atomic.Int64
	wake        chan struct{}
	rounds      chan chan error
	used        chan struct{}
	sessions    chan struct{}
	nonces      podNonces
	admits      hostproto.Shares[uuid.UUID]
	stores      *storeReach

	mu              sync.Mutex
	address         string
	ticketKey       ed25519.PublicKey
	reached         map[string]*podReach
	reaches         int
	redirectedReach map[string]*podReach
	sources         map[netip.Addr]*container
	uses            map[string]int
	down            map[string]time.Time
}

type podReach struct {
	pods      []*hostproto.InternalPod
	addresses map[netip.Addr]struct{}
}

type podNetwork struct {
	address  netip.Addr
	hardware hardwareAddress
	hosts    string
	storage  storageForwards
	attached int64
	renamed  chan struct{}
	named    chan struct{}

	open     int
	forwards int
	tokens   float64
	refilled time.Time
}

func newPodEndpoint(a *Agent, client hostproto.HostDataClient) (*podEndpoint, error) {
	certificate, err := newPodCertificate()
	if err != nil {
		return nil, err
	}
	return &podEndpoint{
		a: a, client: client,
		certificate: certificate,
		admissions:  make(chan struct{}, maxPodAdmissions),
		adoptedHeld: make(chan struct{}),
		wake:        make(chan struct{}, 1),
		rounds:      make(chan chan error),
		used:        make(chan struct{}, 1),
		sessions:    make(chan struct{}, 1),
		nonces:      podNonces{seen: map[[16]byte]struct{}{}},
		stores:      newStoreReach(a.log),
		sources:     map[netip.Addr]*container{},
		uses:        map[string]int{},
		down:        map[string]time.Time{},
	}, nil
}

func newPodCertificate() (tls.Certificate, error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("make the pod endpoint's key: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{podPeerName},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("make the pod endpoint's certificate: %w", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private}, nil
}

func (p *podEndpoint) open(ctx context.Context, builds []containerBridge, route string, fleet bool) error {
	workloads, err := bridgeOf(ctx, p.a.docker, dockerBridge)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", netip.AddrPortFrom(workloads.gateway, 0).String())
	if err != nil {
		return fmt.Errorf("listen for the containers' pod connections: %w", err)
	}
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		_ = listener.Close()
		return fmt.Errorf("the listener for the containers' pod connections has the address %s, which is not TCP", listener.Addr())
	}
	if p.filter, err = installBridgeFilter(workloads, builds, address.AddrPort().Port(), fleet); err != nil {
		_ = listener.Close()
		return err
	}
	p.dialing.Store(true)
	p.a.goOwned(func(ctx context.Context) {
		accept(ctx, p.a, listener, func(raw net.Conn) {
			conn, ok := raw.(*net.TCPConn)
			if !ok {
				return
			}
			if err := p.dial(ctx, conn); err != nil {
				p.a.log.Debug("a container's connection was not opened", "error", err)
			}
		})
	})
	if !fleet || route == "" {
		return nil
	}
	peers, err := p.listen(ctx, net.JoinHostPort(route, strconv.Itoa(hostproto.PodPort)))
	if err != nil {
		p.a.log.Warn("other hosts reach this host's pods only through the server", "error", err)
		return nil
	}
	p.a.goOwned(func(ctx context.Context) { p.serve(ctx, peers) })
	return nil
}

type containerBridge struct {
	device  string
	subnet  netip.Prefix
	gateway netip.Addr
}

func bridgeOf(ctx context.Context, docker *client.Client, name string) (containerBridge, error) {
	inspect, err := docker.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		return containerBridge{}, fmt.Errorf("inspect the %s network: %w", name, err)
	}
	bridge := containerBridge{device: inspect.Network.Options["com.docker.network.bridge.name"]}
	if bridge.device == "" && name == dockerBridge {
		bridge.device = "docker0"
	}
	if bridge.device == "" && len(inspect.Network.ID) >= 12 {
		bridge.device = "br-" + inspect.Network.ID[:12]
	}
	for _, config := range inspect.Network.IPAM.Config {
		if config.Gateway.Is4() && config.Subnet.Addr().Is4() {
			bridge.subnet, bridge.gateway = config.Subnet.Masked(), config.Gateway
		}
	}
	if bridge.device == "" || !bridge.gateway.IsValid() {
		return containerBridge{}, fmt.Errorf("the %s network is not a bridge with an IPv4 address", name)
	}
	return bridge, nil
}

func (p *podEndpoint) listen(ctx context.Context, address string) (net.Listener, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen for pod connections: %w", err)
	}
	p.mu.Lock()
	p.address = listener.Addr().String()
	p.mu.Unlock()
	return listener, nil
}

func (p *podEndpoint) advertised() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.address
}

func (p *podEndpoint) attach(ctx context.Context, c *container) error {
	if !p.dialing.Load() {
		return nil
	}
	select {
	case <-p.adoptedHeld:
	case <-ctx.Done():
		return fmt.Errorf("wait for the adopted containers to be held: %w", ctx.Err())
	}
	endpoint, err := c.endpoint(ctx)
	if err != nil {
		return err
	}
	if endpoint.network != dockerBridge {
		return errors.New("the container is not on the container bridge")
	}
	network := &podNetwork{
		address: endpoint.address, hardware: hardwareAddress(endpoint.hardware), hosts: endpoint.hosts, storage: c.storage, attached: p.attaches.Add(1),
		renamed: make(chan struct{}, 1), named: make(chan struct{}),
		tokens: podDialBurst, refilled: time.Now(),
	}
	c.podNetwork.Store(network)
	if c.hasExited() {
		p.detach(c)
		return errors.New("the container exited before it was attached")
	}
	redirected := make(chan error, 1)
	select {
	case p.rounds <- redirected:
	case <-ctx.Done():
		p.detach(c)
		return fmt.Errorf("attach the container to the bridge table: %w", ctx.Err())
	}
	select {
	case err := <-redirected:
		if err != nil {
			p.detach(c)
			return fmt.Errorf("attach the container to the bridge table: %w", err)
		}
	case <-ctx.Done():
		p.detach(c)
		return fmt.Errorf("attach the container to the bridge table: %w", ctx.Err())
	}
	c.goWork(func(ctx context.Context) { p.name(ctx, c, network) })
	select {
	case <-network.named:
	case <-ctx.Done():
		p.detach(c)
		return fmt.Errorf("name the container's pods: %w", ctx.Err())
	}
	return nil
}

func (p *podEndpoint) attachAdopted(c *container) {
	p.adopting.Add(1)
	c.goWork(func(ctx context.Context) {
		defer p.adopting.Done()
		c.holdAdoptedOrStop(ctx, func(ctx context.Context) error { return p.attach(ctx, c) })
	})
}

func (p *podEndpoint) removeStaleTablesOnceAdoptedAttach(ctx context.Context) {
	close(p.adoptedHeld)
	p.adopting.Wait()
	if p.filter == nil || ctx.Err() != nil {
		return
	}
	if err := removeStaleTables(); err != nil {
		p.a.log.Error("the bridge tables of agents that are gone remain", "error", err)
	}
}

func (p *podEndpoint) detach(c *container) {
	if c.podNetwork.Swap(nil) != nil {
		signal(p.wake)
	}
}

func (p *podEndpoint) update(networks *hostproto.InternalNetworks) {
	next := map[string]*podReach{}
	for _, network := range networks.GetNetworks() {
		reach := &podReach{pods: network.GetPods(), addresses: map[netip.Addr]struct{}{}}
		for _, pod := range network.GetPods() {
			if address, err := netip.ParseAddr(pod.GetAddress()); err == nil && address.Is4() {
				reach.addresses[address] = struct{}{}
			}
		}
		for _, id := range network.GetContainerIds() {
			next[id] = reach
		}
	}
	p.mu.Lock()
	p.reached = next
	p.reaches++
	p.ticketKey = networks.GetTicketKey()
	p.mu.Unlock()
	signal(p.wake)
}

func (p *podEndpoint) name(ctx context.Context, c *container, network *podNetwork) {
	ticker := time.NewTicker(podNamesInterval)
	defer ticker.Stop()
	failure := ""
	for first := true; ; first = false {
		p.mu.Lock()
		reached, known := p.redirectedReach[c.id], p.redirectedReach != nil
		p.mu.Unlock()
		if known {
			var pods []*hostproto.InternalPod
			if reached != nil {
				pods = reached.pods
			}
			now := ""
			if err := writePodNames(network.hosts, pods); err != nil {
				now = err.Error()
			}
			if now != failure && now != "" {
				c.log.Warn("the container's hosts file does not name its pods", "error", now)
			}
			failure = now
		}
		if first {
			close(network.named)
		}
		select {
		case <-ctx.Done():
			return
		case <-network.renamed:
		case <-ticker.C:
		}
	}
}

func (p *podEndpoint) reconcile(ctx context.Context) {
	named := 0
	watch := time.NewTicker(bridgeTableWatch)
	defer watch.Stop()
	behind := false
	failures := map[string]string{}
	failed := func(what string, err error) bool {
		text := ""
		if err != nil {
			text = err.Error()
		}
		if text != "" && text != failures[what] {
			p.a.log.Error(what, "error", err)
		}
		failures[what] = text
		return err != nil
	}
	for {
		var redirected chan error
		watched := false
		select {
		case <-ctx.Done():
			if p.filter != nil {
				if err := p.filter.leave(p.keepsContainersWhileAway()); err != nil {
					p.a.log.Error("leaving the bridge table failed", "error", err)
				}
			}
			return
		case <-p.wake:
		case redirected = <-p.rounds:
		case <-watch.C:
			watched = true
		}
		if p.filter != nil {
			restored, err := p.filter.restore()
			if !failed("the bridge table is gone and was not installed again", err) && restored {
				p.a.log.Warn("the bridge table was removed under the agent and is installed again")
			}
			behind = behind || restored
		}
		if watched && !behind {
			continue
		}
		p.mu.Lock()
		reached, reaches := p.reached, p.reaches
		p.mu.Unlock()
		sources := map[netip.Addr]*container{}
		latest := map[netip.Addr]*podNetwork{}
		for _, c := range p.a.trackedContainers() {
			network := c.podNetwork.Load()
			if network == nil {
				continue
			}
			if other := latest[network.address]; other != nil && other.attached > network.attached {
				continue
			}
			sources[network.address], latest[network.address] = c, network
		}
		pods, containers, hardware := map[podPair]struct{}{}, map[netip.Addr]struct{}{}, map[hardwareAddress]struct{}{}
		storage := map[storageForward]struct{}{}
		for address, c := range sources {
			containers[address], hardware[latest[address].hardware] = struct{}{}, struct{}{}
			for destination := range latest[address].storage {
				storage[storageForward{container: address, destination: destination}] = struct{}{}
			}
			if reach := reached[c.id]; reach != nil {
				for pod := range reach.addresses {
					pods[podPair{container: address, pod: pod}] = struct{}{}
				}
			}
		}
		var err error
		if p.filter != nil {
			err = p.filter.redirect(pods, storage, containers, hardware)
			behind = failed("updating the bridge table failed", err)
			behind = failed("updating the egress counters failed", p.filter.count(sources)) || behind
		}
		p.mu.Lock()
		p.sources = sources
		if err == nil {
			p.redirectedReach = reached
		}
		p.mu.Unlock()
		if err == nil && reaches != named {
			named = reaches
			for _, network := range latest {
				signal(network.renamed)
			}
		}
		if redirected != nil {
			redirected <- err
		}
	}
}

func (p *podEndpoint) keepsContainersWhileAway() bool {
	return !p.removed.Load() && slices.ContainsFunc(p.a.trackedContainers(), func(c *container) bool { return c.podNetwork.Load() != nil })
}

func accept(ctx context.Context, a *Agent, listener net.Listener, handle func(net.Conn)) {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	var conns sync.WaitGroup
	defer conns.Wait()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				a.log.Error("accepting pod connections failed", "error", err)
			}
			return
		}
		conns.Go(func() {
			closeOnStop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer closeOnStop()
			defer func() { _ = conn.Close() }()
			handle(conn)
		})
	}
}

func (p *podEndpoint) dial(ctx context.Context, conn *net.TCPConn) error {
	pod, err := originalDestination(conn)
	if err != nil {
		return fmt.Errorf("read the connection's destination: %w", err)
	}
	remote, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return errors.New("the connection has no TCP source")
	}
	source := remote.AddrPort().Addr().Unmap()
	if names, done, storage, err := p.forwarder(source, pod); storage {
		if err != nil {
			return err
		}
		defer done()
		return p.stores.forward(ctx, conn, pod, names)
	}
	container, done, err := p.dialer(source, pod.Addr())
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

func (p *podEndpoint) dialer(source, pod netip.Addr) (string, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.sources[source]
	if c == nil {
		return "", nil, fmt.Errorf("no container connects from %s", source)
	}
	network := c.podNetwork.Load()
	if network == nil || network.address != source {
		return "", nil, fmt.Errorf("container %s left %s", c.id, source)
	}
	reached := p.reached[c.id]
	if reached == nil {
		return "", nil, fmt.Errorf("container %s reaches no pods", c.id)
	}
	if _, ok := reached.addresses[pod]; !ok {
		return "", nil, fmt.Errorf("%s is no pod of container %s's workspace", pod, c.id)
	}
	now := time.Now()
	network.tokens = min(podDialBurst, network.tokens+now.Sub(network.refilled).Seconds()*podDialRate)
	network.refilled = now
	if network.tokens < 1 || network.open >= maxPodDials {
		return "", nil, fmt.Errorf("container %s opens pod connections faster than %d a second or holds %d open", c.id, podDialRate, maxPodDials)
	}
	network.tokens--
	network.open++
	return c.id, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		network.open--
	}, nil
}

var (
	errPodNotHere      = errors.New("the pod's container does not run on this host")
	errPeerUnreachable = errors.New("the pod's host did not answer")
	errPeerBusy        = errors.New("the pod's host has no room for another connection of the workspace")
)

func (p *podEndpoint) direct(ctx context.Context, route *hostproto.PodRoute, port int) (hostproto.Stream, func(), error) {
	conn, release, err := p.local(ctx, route.GetContainerId(), port)
	if err == nil {
		return conn, release, nil
	}
	if !errors.Is(err, errPodNotHere) {
		p.a.log.Debug("the pod's port did not open on this host", "container_id", route.GetContainerId(), "error", err)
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
		p.a.log.Debug("a pod's host was not reached directly", "address", address, "error", err)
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

func (p *podEndpoint) local(ctx context.Context, container string, port int) (*hostproto.BufferedConn, func(), error) {
	c := p.a.lookup(container)
	if c == nil || !c.reachable() {
		return nil, nil, errPodNotHere
	}
	conn, err := dialPort(ctx, filepath.Join(c.linkDir(), controlSocketName), port)
	if err != nil {
		return nil, nil, err
	}
	c.served()
	p.mu.Lock()
	p.uses[container]++
	p.mu.Unlock()
	signal(p.used)
	return conn, sync.OnceFunc(func() {
		p.mu.Lock()
		if p.uses[container]--; p.uses[container] == 0 {
			delete(p.uses, container)
		}
		p.mu.Unlock()
		signal(p.used)
	}), nil
}

func (p *podEndpoint) sessionOpened() { signal(p.sessions) }

func (p *podEndpoint) keepUsed(ctx context.Context) {
	ticker := time.NewTicker(podUseInterval)
	defer ticker.Stop()
	var reported []string
	for {
		changed := false
		select {
		case <-ctx.Done():
			return
		case <-p.used:
			changed = true
		case <-p.sessions:
		case <-ticker.C:
		}
		p.mu.Lock()
		used := slices.Sorted(maps.Keys(p.uses))
		p.mu.Unlock()
		if changed && slices.Equal(used, reported) || !changed && len(used) == 0 {
			continue
		}
		reported = used
		p.a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_PodConnections{
			PodConnections: &hostproto.PodConnections{ContainerIds: used},
		}})
	}
}

func (p *podEndpoint) dialPeer(ctx context.Context, route *hostproto.PodRoute) (*tls.Conn, error) {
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
	conn := tls.Client(raw, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: onlyThePeer, ServerName: podPeerName})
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
	case podAdmitted:
		_ = conn.SetDeadline(time.Time{})
		return conn, nil
	case podBusy:
		_ = conn.Close()
		return nil, errPeerBusy
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("%w: the pod's host refused it", hostproto.ErrPodTicket)
	}
}

func (p *podEndpoint) serve(ctx context.Context, listener net.Listener) {
	config := &tls.Config{Certificates: []tls.Certificate{p.certificate}, MinVersion: tls.VersionTLS13}
	accept(ctx, p.a, listener, func(raw net.Conn) { p.admit(ctx, tls.Server(raw, config)) })
}

func (p *podEndpoint) admit(ctx context.Context, conn *tls.Conn) {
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
		_, _ = conn.Write([]byte{podBusy})
		return
	case errors.Is(err, hostproto.ErrPodTicketExpired):
		p.a.log.Warn("refused a pod connection whose ticket expired; this host's clock may run ahead", "peer", conn.RemoteAddr().String())
	case err != nil:
		p.a.log.Debug("refused a pod connection", "error", err)
	}
	if err != nil {
		_, _ = conn.Write([]byte{podRefused})
		return
	}
	defer release()
	defer func() { _ = pod.Close() }()
	if _, err := conn.Write([]byte{podAdmitted}); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	hostproto.Splice(ctx, conn, pod)
}

func (p *podEndpoint) admitted(ctx context.Context, raw []byte) (*hostproto.BufferedConn, func(), error) {
	p.mu.Lock()
	key := p.ticketKey
	p.mu.Unlock()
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
