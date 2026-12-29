// Package traffic is the program that carries a host's traffic: requests from
// the edge to containers, the containers' connections to pods and to the
// platform's storage, and their API calls. The host's agent starts it, directs
// it over TrafficControl and is not needed for what is already open, so an
// agent that restarts or updates cuts nothing. A build that replaces another
// runs beside it until the old one has finished what it holds.
package traffic

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/serverlink"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// orphanWait is how long the program goes on without an agent. A host whose
// agent stays away longer is offline to the server, which gives it nothing.
const orphanWait = 10 * time.Minute

// ControlDir holds the Control of each program of a host, under its SocketDir.
const ControlDir = "traffic"

// Config is what an agent starts the program with, as JSON on its standard
// input since it holds the host's credentials.
type Config struct {
	// Build names the program and this configuration in reports.
	Build     string
	Server    serverlink.Server
	HostToken string
	// Control is the Unix socket the program serves TrafficControl on.
	Control string
	// SocketDir holds each container's link directory, named by its id.
	SocketDir string
	// Gateway is the host's address on the container bridge.
	Gateway netip.Addr
	// PodAddress is where other hosts connect to pods here, as host:port.
	// Empty when they reach them only through the server.
	PodAddress string
	// Certificate and Key, in DER and PKCS #8, are the pod endpoint's.
	Certificate, Key []byte
}

// ReadConfig reads a Config as an agent writes it.
func ReadConfig(r io.Reader) (Config, error) {
	var cfg Config
	if err := json.NewDecoder(r).Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("read the traffic program's configuration: %w", err)
	}
	return cfg, nil
}

// Process is the process of the program that serves control.
func Process(ctx context.Context, control string) (int, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", control)
	if err != nil {
		return 0, fmt.Errorf("reach a traffic program: %w", err)
	}
	defer func() { _ = conn.Close() }()
	served, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, errors.New("the traffic program's socket is not a Unix socket")
	}
	raw, err := served.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("reach a traffic program's socket: %w", err)
	}
	var peer *unix.Ucred
	var failure error
	if err := raw.Control(func(fd uintptr) { peer, failure = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, fmt.Errorf("reach a traffic program's socket: %w", err)
	}
	if failure != nil {
		return 0, fmt.Errorf("read a traffic program's process: %w", failure)
	}
	return int(peer.Pid), nil
}

// Program is one running traffic program.
type Program struct {
	hostproto.UnimplementedTrafficControlServer
	cfg      Config
	log      *slog.Logger
	server   hostproto.HostServiceClient
	requests *requests
	pods     *podLink
	work     sync.WaitGroup

	finishing context.Context
	finish    context.CancelFunc
	// told is closed once the program knows what runs here, and networked once
	// it knows the pods' networks too.
	told, networked chan struct{}

	// applying is held while a state is made to hold, so states hold in the
	// order they came. It guards each container's calls.
	applying sync.Mutex

	mu         sync.Mutex
	changed    chan struct{}
	attached   *attachment
	orphaned   *time.Timer
	containers map[string]*container
	sources    map[netip.Addr]*container
	reached    map[string]podReach
	key        ed25519.PublicKey
	listening  bool
	open       int
	port       int32
	podAddress string
}

type attachment struct{ end context.CancelFunc }

type container struct {
	id       string
	dir      string
	database bool
	requests *http.Transport
	control  *http.Transport
	ports    *http.Transport
	gone     chan struct{}
	calls    *containerServer

	// The program's mu guards what follows.
	address      netip.Addr
	storage      StorageForwards
	admits       *bool
	linked       chan struct{}
	back         chan struct{}
	traceparents map[string]string
	served       bool
	uses         int
	dials        int
	forwards     int
	tokens       float64
	refilled     time.Time
}

func newProgram(ctx context.Context, cfg Config, log *slog.Logger, data hostproto.HostDataClient, server hostproto.HostServiceClient, certificate tls.Certificate) *Program {
	p := &Program{
		cfg: cfg, log: log, server: server,
		changed:    make(chan struct{}),
		told:       make(chan struct{}),
		networked:  make(chan struct{}),
		containers: map[string]*container{},
		sources:    map[netip.Addr]*container{},
	}
	p.finishing, p.finish = context.WithCancel(ctx)
	p.requests = &requests{p: p, client: data}
	p.pods = newPodLink(p, data, certificate)
	return p
}

// Run carries the host's traffic until an agent has it finish and what is
// open has ended, or ctx ends. It calls ready once it serves cfg.Control.
func Run(ctx context.Context, cfg Config, log *slog.Logger, tracing *telemetry.Telemetry, ready func()) error {
	key, err := x509.ParsePKCS8PrivateKey(cfg.Key)
	if err != nil {
		return fmt.Errorf("read the pod endpoint's key: %w", err)
	}
	conns := serverlink.NewConns(cfg.Server, cfg.HostToken, tracing)
	defer conns.Close()
	data, err := conns.Dial()
	if err != nil {
		return err
	}
	calls, err := conns.Dial()
	if err != nil {
		return err
	}
	clock, err := serverlink.OpenKernelClock()
	if err != nil {
		return err
	}
	defer func() { _ = clock.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p := newProgram(ctx, cfg, log, hostproto.NewHostDataClient(data), hostproto.NewHostServiceClient(calls),
		tls.Certificate{Certificate: [][]byte{cfg.Certificate}, PrivateKey: key})
	defer func() {
		cancel()
		p.stopCalls()
		p.work.Wait()
	}()
	p.work.Go(func() {
		err := serverlink.WatchSleep(ctx, clock, func(slept time.Duration) {
			log.Info("resumed from sleep; reconnecting", "slept_seconds", slept.Seconds())
			conns.Redial(ctx)
		})
		if ctx.Err() == nil {
			log.Error("a resume from sleep would go unseen", "error", err)
		}
	})
	return p.carry(ctx, ready)
}

func (p *Program) carry(ctx context.Context, ready func()) error {
	redirected, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", netip.AddrPortFrom(p.cfg.Gateway, 0).String())
	if err != nil {
		return fmt.Errorf("listen for the containers' pod connections: %w", err)
	}
	address, ok := redirected.Addr().(*net.TCPAddr)
	if !ok {
		return errors.Join(fmt.Errorf("the listener for the containers' pod connections has the address %s, which is not TCP", redirected.Addr()), redirected.Close())
	}
	p.port = arith.ClampInt32(address.Port)
	fromContainers := p.take(ctx, redirected, func(conn net.Conn) { p.pods.takeRedirected(ctx, conn) })
	var fromHosts *taker
	if p.cfg.PodAddress != "" {
		if fromHosts, err = p.takePeers(ctx, p.cfg.PodAddress); err != nil {
			p.log.Warn("other hosts reach this host's pods only through the server", "error", err)
		}
	}
	control, err := p.serveControl(ctx)
	if err != nil {
		return err
	}
	defer control()
	p.orphan()
	ready()
	served := make(chan struct{})
	p.work.Go(func() {
		defer close(served)
		select {
		case <-p.told:
			p.requests.run(ctx)
		case <-p.finishing.Done():
		}
	})
	<-p.finishing.Done()
	p.log.Info("finishing what is open")
	p.notify()
	var ending sync.WaitGroup
	if fromHosts != nil {
		ending.Go(fromHosts.finish)
	}
	for _, calls := range p.heldCalls() {
		ending.Go(calls.finish)
	}
	ending.Wait()
	<-served
	// The host may redirect connections here until the agent told it otherwise,
	// so they are taken for as long as anything else keeps the program open.
	for changed, open := p.held(); open > 0; changed, open = p.held() {
		<-changed
	}
	fromContainers.finish()
	return nil
}

// takePeers shares the address with another program on the host, so one that
// takes over listens before the other stops.
func (p *Program) takePeers(ctx context.Context, address string) (*taker, error) {
	shared := net.ListenConfig{Control: func(_, _ string, conn syscall.RawConn) error {
		var failure error
		err := conn.Control(func(fd uintptr) { failure = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) })
		return errors.Join(err, failure)
	}}
	listener, err := shared.Listen(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen for pod connections: %w", err)
	}
	p.mu.Lock()
	p.podAddress = listener.Addr().String()
	p.mu.Unlock()
	return p.take(ctx, listener, func(conn net.Conn) { p.pods.takePeer(ctx, conn) }), nil
}

func (p *Program) serveControl(ctx context.Context) (stop func(), err error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", p.cfg.Control)
	if err != nil {
		return nil, fmt.Errorf("listen for the agent: %w", err)
	}
	if err := os.Chmod(p.cfg.Control, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("restrict the agent's socket: %w", err), listener.Close())
	}
	server := grpc.NewServer(grpc.WaitForHandlers(true), grpc.MaxRecvMsgSize(serverlink.MaxMessageBytes))
	hostproto.RegisterTrafficControlServer(server, p)
	p.work.Go(func() { _ = server.Serve(listener) })
	return server.Stop, nil
}

// Attach implements TrafficControl.
func (p *Program) Attach(stream grpc.BidiStreamingServer[hostproto.TrafficState, hostproto.TrafficReport]) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	mine := &attachment{end: cancel}
	p.mu.Lock()
	if p.attached != nil {
		p.attached.end()
	}
	p.attached = mine
	if p.orphaned != nil {
		p.orphaned.Stop()
	}
	p.mu.Unlock()
	defer p.orphan()
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.attached == mine {
			p.attached = nil
		}
	}()
	var applied int64
	states, failed := make(chan *hostproto.TrafficState), make(chan error, 1)
	p.work.Go(func() { hostproto.Pump(ctx, stream.Recv, states, failed) })
	for {
		changed, report := p.report()
		report.Applied = applied
		if err := stream.Send(report); err != nil {
			return fmt.Errorf("report to the agent: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			return fmt.Errorf("follow the agent: %w", err)
		case <-changed:
		case state := <-states:
			if !p.apply(p.finishing, mine, state) {
				return nil
			}
			applied = state.GetRevision()
		}
	}
}

// orphan finishes the program unless an agent attaches in time.
func (p *Program) orphan() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.attached != nil {
		return
	}
	if p.orphaned != nil {
		p.orphaned.Stop()
	}
	p.orphaned = time.AfterFunc(orphanWait, func() {
		p.log.Warn("no agent has directed this program for a while; it finishes", "waited", orphanWait)
		p.finish()
	})
}

func (p *Program) notify() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notifyLocked()
}

func (p *Program) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *Program) report() (changed <-chan struct{}, report *hostproto.TrafficReport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	report = &hostproto.TrafficReport{
		Build: p.cfg.Build, Port: p.port, PodAddress: p.podAddress, Listening: p.listening, Finishing: p.finishing.Err() != nil,
	}
	for _, id := range slices.Sorted(maps.Keys(p.containers)) {
		c := p.containers[id]
		if c.uses > 0 {
			report.UsedPods = append(report.UsedPods, id)
		}
		if c.served {
			report.Served = append(report.Served, id)
		}
	}
	return p.changed, report
}

// apply makes state hold, or reports false when a later agent has attached.
func (p *Program) apply(ctx context.Context, from *attachment, state *hostproto.TrafficState) bool {
	p.applying.Lock()
	defer p.applying.Unlock()
	p.mu.Lock()
	if p.attached != from {
		p.mu.Unlock()
		return false
	}
	gone := p.containers
	p.containers = make(map[string]*container, len(state.GetContainers()))
	given := map[netip.Addr]*container{}
	var away, here []*container
	for _, told := range state.GetContainers() {
		c := gone[told.GetContainerId()]
		if c == nil {
			c = p.newContainer(told)
		}
		delete(gone, c.id)
		p.containers[c.id] = c
		p.tellLocked(c, told)
		if told.Address != nil && c.address.IsValid() {
			given[c.address] = c
		}
		if told.GetAway() {
			away = append(away, c)
		} else {
			here = append(here, c)
		}
	}
	p.sources = map[netip.Addr]*container{}
	for _, c := range p.containers {
		if c.address.IsValid() {
			p.sources[c.address] = c
		}
	}
	maps.Copy(p.sources, given)
	if networks := state.GetNetworks(); networks != nil {
		if p.reached == nil {
			close(p.networked)
		}
		p.reached, p.key = reachOf(networks), networks.GetTicketKey()
	}
	p.mu.Unlock()
	for _, c := range gone {
		close(c.gone)
		c.closeSockets()
	}
	serves := !state.GetSuperseded() && !state.GetFinish() && p.finishing.Err() == nil
	for _, c := range away {
		c.closeSockets()
		if serves {
			if err := os.Remove(filepath.Join(c.dir, APISocket)); err != nil && !errors.Is(err, os.ErrNotExist) {
				p.log.Warn("removing a container's API socket failed", "container_id", c.id, "error", err)
			}
		}
	}
	for _, c := range here {
		if c.calls != nil || !serves {
			continue
		}
		calls, err := p.serveContainer(ctx, c)
		if err != nil {
			p.log.Error("a container reaches no API", "container_id", c.id, "error", err)
			continue
		}
		c.calls = calls
	}
	if state.GetFinish() {
		p.finish()
	}
	select {
	case <-p.told:
	default:
		close(p.told)
	}
	return true
}

func (p *Program) newContainer(told *hostproto.TrafficContainer) *container {
	id := told.GetContainerId()
	c := &container{
		id: id, dir: filepath.Join(p.cfg.SocketDir, id), database: told.GetDatabase(),
		gone: make(chan struct{}), linked: make(chan struct{}),
		tokens: podDialBurst, refilled: time.Now(),
	}
	c.requests = SocketTransport(p.supervisorDial(c, HTTPSocket))
	c.control = SocketTransport(p.supervisorDial(c, ControlSocket))
	c.ports = PortTransport(p.supervisorDial(c, ControlSocket))
	return c
}

func (p *Program) tellLocked(c *container, told *hostproto.TrafficContainer) {
	if told.Address != nil {
		c.address = netip.Addr{}
		if address, err := netip.ParseAddr(told.GetAddress()); err == nil {
			c.address = address
		}
	}
	storage, err := ParseStorageForwards(told.GetStorageEndpoints())
	if err != nil {
		p.log.Error("the container reaches the platform's storage through no forward", "container_id", c.id, "error", err)
	}
	c.storage = storage
	if told.Admits != nil {
		if c.admits == nil {
			close(c.linked)
		}
		c.admits = told.Admits
	}
	c.traceparents = told.GetTraceparents()
	switch away := told.GetAway(); {
	case away && c.back == nil:
		c.back = make(chan struct{})
	case !away && c.back != nil:
		close(c.back)
		c.back = nil
	}
}

func (c *container) closeSockets() {
	if c.calls != nil {
		c.calls.stop()
		c.calls = nil
	}
	for _, t := range []*http.Transport{c.requests, c.control, c.ports} {
		t.CloseIdleConnections()
	}
}

func (p *Program) heldCalls() []*containerServer {
	p.applying.Lock()
	defer p.applying.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	var held []*containerServer
	for _, c := range p.containers {
		if c.calls != nil {
			held = append(held, c.calls)
		}
	}
	return held
}

func (p *Program) stopCalls() {
	for _, calls := range p.heldCalls() {
		calls.stop()
	}
}

func reachOf(networks *hostproto.InternalNetworks) map[string]podReach {
	reached := map[string]podReach{}
	for _, network := range networks.GetNetworks() {
		reach := podReach{}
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

func (p *Program) lookup(id string) *container {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.containers[id]
}

// ticketKey is nil when no agent says in time what tickets are signed with.
func (p *Program) ticketKey(ctx context.Context) ed25519.PublicKey {
	timer := time.NewTimer(networksWait)
	defer timer.Stop()
	select {
	case <-p.networked:
	case <-timer.C:
	case <-ctx.Done():
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.key
}

func (p *Program) setListening(listening bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listening = listening
	p.notifyLocked()
}

// taken counts the connections of takers.
func (p *Program) taken(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open += n
	if p.finishing.Err() != nil {
		p.notifyLocked()
	}
}

func (p *Program) held() (changed <-chan struct{}, open int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed, p.open
}

func (p *Program) served(c *container) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !c.served {
		c.served = true
		p.notifyLocked()
	}
}

// use counts a pod connection to c until the function it returns is called.
func (p *Program) use(c *container) func() {
	p.served(c)
	p.countUse(c, 1)
	return sync.OnceFunc(func() { p.countUse(c, -1) })
}

func (p *Program) countUse(c *container, n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := c.uses
	c.uses += n
	if before == 0 || c.uses == 0 {
		p.notifyLocked()
	}
}

// admits is what c's supervisor said of admission. It waits for a supervisor
// that has not linked to the agent yet, and known is false when that takes too
// long.
func (p *Program) admits(ctx context.Context, c *container) (admits, known bool) {
	timer := time.NewTimer(admitsWait)
	defer timer.Stop()
	select {
	case <-c.linked:
	case <-c.gone:
		return false, false
	case <-timer.C:
		return false, false
	case <-ctx.Done():
		return false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return *c.admits, true
}

func (p *Program) supervisorDial(c *container, socket string) SupervisorDial {
	path := filepath.Join(c.dir, socket)
	return func(ctx context.Context) (net.Conn, error) {
		if err := p.awaitSupervisor(ctx, c); err != nil {
			return nil, &net.OpError{Op: "dial", Net: "unix", Addr: &net.UnixAddr{Name: path, Net: "unix"}, Err: err}
		}
		return DialSupervisor(ctx, path)
	}
}

func (p *Program) awaitSupervisor(ctx context.Context, c *container) error {
	p.mu.Lock()
	back := c.back
	p.mu.Unlock()
	if back == nil {
		return nil
	}
	p.log.Debug("a connection waits for the supervisor to reattach after a checkpoint", "container_id", c.id)
	select {
	case <-back:
		return nil
	case <-c.gone:
		return errors.New("the container exited")
	case <-ctx.Done():
		return fmt.Errorf("wait for the supervisor to reattach: %w", ctx.Err())
	}
}

func (p *Program) taskContext(ctx context.Context, c *container, task string) context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	return telemetry.WithTraceParent(ctx, c.traceparents[task])
}

// dialer admits a connection from source to pod and returns the container
// that opens it.
func (p *Program) dialer(source, pod netip.Addr) (string, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.sources[source]
	if c == nil {
		return "", nil, fmt.Errorf("no container connects from %s", source)
	}
	reached := p.reached[c.id]
	if reached == nil {
		return "", nil, fmt.Errorf("container %s reaches no pods", c.id)
	}
	if _, ok := reached[pod]; !ok {
		return "", nil, fmt.Errorf("%s is no pod of container %s's workspace", pod, c.id)
	}
	now := time.Now()
	c.tokens = min(podDialBurst, c.tokens+now.Sub(c.refilled).Seconds()*podDialRate)
	c.refilled = now
	if c.tokens < 1 || c.dials >= maxPodDials {
		return "", nil, fmt.Errorf("container %s opens pod connections faster than %d a second or holds %d open", c.id, podDialRate, maxPodDials)
	}
	c.tokens--
	c.dials++
	return c.id, p.giveBack(&c.dials), nil
}

// forwarder admits a connection from source to a destination of the platform's
// storage and returns the names it may ask for there. ok is false for a
// destination that is none.
func (p *Program) forwarder(source netip.Addr, destination netip.AddrPort) (names []string, done func(), ok bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.sources[source]
	if c == nil {
		return nil, nil, false, nil
	}
	if names, ok = c.storage[destination]; !ok {
		return nil, nil, false, nil
	}
	if c.forwards >= maxStorageForwards {
		return nil, nil, true, fmt.Errorf("container %s holds %d connections to storage open", c.id, maxStorageForwards)
	}
	c.forwards++
	return names, p.giveBack(&c.forwards), true, nil
}

func (p *Program) giveBack(count *int) func() {
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		*count--
	}
}
