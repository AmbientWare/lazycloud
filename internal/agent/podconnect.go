package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

const (
	podUseInterval   = 10 * time.Second
	podNamesInterval = 10 * time.Second
	dockerBridge     = "bridge"
	podIdentityFile  = "pod-endpoint.json"
)

// podEndpoint holds the host's containers to the container bridge and has
// their pod and storage connections redirected to the traffic program.
type podEndpoint struct {
	a           *Agent
	identity    podIdentity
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
	networked   chan struct{}

	mu              sync.Mutex
	networks        *hostproto.InternalNetworks
	reached         map[string]*podReach
	reaches         int
	redirectedReach map[string]*podReach
}

type podReach struct {
	pods      []*hostproto.InternalPod
	addresses map[netip.Addr]struct{}
}

type podNetwork struct {
	address  netip.Addr
	hardware hardwareAddress
	hosts    string
	storage  traffic.StorageForwards
	attached int64
	renamed  chan struct{}
	named    chan struct{}
}

func newPodEndpoint(a *Agent) (*podEndpoint, error) {
	identity, err := loadPodIdentity(a.cfg.StateDir)
	if err != nil {
		return nil, err
	}
	return &podEndpoint{
		a:           a,
		identity:    identity,
		adoptedHeld: make(chan struct{}),
		wake:        make(chan struct{}, 1),
		rounds:      make(chan chan error),
		used:        make(chan struct{}, 1),
		sessions:    make(chan struct{}, 1),
		networked:   make(chan struct{}),
	}, nil
}

// podIdentity is what other hosts know this host's pod endpoint by, in DER
// and PKCS #8. It is kept, so a traffic program outlives the agent that
// started it.
type podIdentity struct {
	Certificate []byte `json:"certificate"`
	Key         []byte `json:"key"`
}

func loadPodIdentity(stateDir string) (podIdentity, error) {
	path := filepath.Join(stateDir, podIdentityFile)
	data, err := os.ReadFile(path) //nolint:gosec // A constant name in the operator's state directory.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return podIdentity{}, fmt.Errorf("read the pod endpoint's identity: %w", err)
	}
	var identity podIdentity
	if err == nil && json.Unmarshal(data, &identity) == nil && len(identity.Certificate) > 0 && len(identity.Key) > 0 {
		return identity, nil
	}
	if identity, err = newPodIdentity(); err != nil {
		return podIdentity{}, err
	}
	if data, err = json.Marshal(identity); err != nil {
		return podIdentity{}, fmt.Errorf("encode the pod endpoint's identity: %w", err)
	}
	if err := hostproto.WriteFile(path, data, 0o600); err != nil {
		return podIdentity{}, fmt.Errorf("save the pod endpoint's identity: %w", err)
	}
	return identity, nil
}

func newPodIdentity() (podIdentity, error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return podIdentity{}, fmt.Errorf("make the pod endpoint's key: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{traffic.PodPeerName},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		return podIdentity{}, fmt.Errorf("make the pod endpoint's certificate: %w", err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return podIdentity{}, fmt.Errorf("encode the pod endpoint's key: %w", err)
	}
	return podIdentity{Certificate: der, Key: key}, nil
}

func (p *podEndpoint) open(ctx context.Context, builds []containerBridge, route string, fleet bool) error {
	workloads, err := bridgeOf(ctx, p.a.docker, dockerBridge)
	if err != nil {
		return err
	}
	podAddress := ""
	if fleet && route != "" {
		podAddress = net.JoinHostPort(route, strconv.Itoa(hostproto.PodPort))
	}
	if err := p.a.traffic.configure(workloads.gateway, podAddress, p.identity); err != nil {
		return err
	}
	if err := p.a.traffic.open(ctx); err != nil {
		return err
	}
	port, ok := p.a.traffic.port()
	if !ok {
		return errors.New("the traffic program ended as it started")
	}
	if p.filter, err = installBridgeFilter(p.a.identity.HostID, workloads, builds, port, fleet); err != nil {
		return err
	}
	p.dialing.Store(true)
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

// takeOverOnceAdoptedAttach removes the tables of earlier agents, which
// redirect to the traffic programs those started, once this agent's own holds
// everything they do.
func (p *podEndpoint) takeOverOnceAdoptedAttach(ctx context.Context) {
	close(p.adoptedHeld)
	p.adopting.Wait()
	select {
	case <-p.networked:
	case <-ctx.Done():
		return
	}
	if p.filter == nil {
		return
	}
	if err := p.filter.removeStaleTables(); err != nil {
		p.a.log.Error("the bridge tables of agents that are gone remain", "error", err)
		return
	}
	p.a.traffic.release()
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
	p.networks = networks
	p.mu.Unlock()
	signal(p.wake)
}

func (p *podEndpoint) networksNow() *hostproto.InternalNetworks {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.networks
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
		err := p.a.traffic.apply(ctx)
		if err == nil && p.filter != nil {
			err = p.redirectTo(p.a.traffic.port())
		}
		if err == nil && p.filter != nil {
			err = p.filter.redirect(pods, storage, containers, hardware)
			behind = failed("updating the bridge table failed", err)
			behind = failed("updating the egress counters failed", p.filter.count(sources)) || behind
		}
		p.mu.Lock()
		first := err == nil && reached != nil && p.redirectedReach == nil
		if err == nil {
			p.redirectedReach = reached
		}
		p.mu.Unlock()
		if first {
			close(p.networked)
		}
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

// redirectTo follows a traffic program that started in place of one that
// ended, on a port of its own.
func (p *podEndpoint) redirectTo(port uint16, runs bool) error {
	if !runs {
		return errors.New("no traffic program takes the containers' connections")
	}
	if p.filter.port == port {
		return nil
	}
	p.filter.port = port
	return p.filter.install()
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
		used := p.a.traffic.usedPods()
		if changed && slices.Equal(used, reported) || !changed && len(used) == 0 {
			continue
		}
		reported = used
		p.a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_PodConnections{
			PodConnections: &hostproto.PodConnections{ContainerIds: used},
		}})
	}
}
