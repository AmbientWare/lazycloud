package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type podEndpoint struct {
	a           *Agent
	identity    traffic.PodIdentity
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

	mu         sync.Mutex
	networks   *hostproto.InternalNetworks
	redirected *hostproto.InternalNetworks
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

func loadPodIdentity(stateDir string) (traffic.PodIdentity, error) {
	path := filepath.Join(stateDir, podIdentityFile)
	data, err := os.ReadFile(path) //nolint:gosec // A constant name in the operator's state directory.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return traffic.PodIdentity{}, fmt.Errorf("read the pod endpoint's identity: %w", err)
	}
	var identity traffic.PodIdentity
	if err == nil && json.Unmarshal(data, &identity) == nil && len(identity.Certificate) > 0 && len(identity.Key) > 0 {
		return identity, nil
	}
	if identity, err = traffic.NewPodIdentity(); err != nil {
		return traffic.PodIdentity{}, err
	}
	if data, err = json.Marshal(identity); err != nil {
		return traffic.PodIdentity{}, fmt.Errorf("encode the pod endpoint's identity: %w", err)
	}
	if err := hostproto.WriteFile(path, data, 0o600); err != nil {
		return traffic.PodIdentity{}, fmt.Errorf("save the pod endpoint's identity: %w", err)
	}
	return identity, nil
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
	p.a.traffic.finishOthers()
}

func (p *podEndpoint) detach(c *container) {
	if c.podNetwork.Swap(nil) != nil {
		signal(p.wake)
	}
}

func (p *podEndpoint) update(networks *hostproto.InternalNetworks) {
	p.mu.Lock()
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
		redirected := p.redirected
		p.mu.Unlock()
		if redirected != nil {
			now := ""
			if err := writePodNames(network.hosts, podsNamed(redirected, c.id)); err != nil {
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

func podsNamed(networks *hostproto.InternalNetworks, container string) []*hostproto.InternalPod {
	for _, network := range networks.GetNetworks() {
		if slices.Contains(network.GetContainerIds(), container) {
			return network.GetPods()
		}
	}
	return nil
}

func (p *podEndpoint) reconcile(ctx context.Context) {
	var named *hostproto.InternalNetworks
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
		networks := p.networksNow()
		reached := traffic.PodsReached(networks)
		sources := map[netip.Addr]*container{}
		latest := map[netip.Addr]*podNetwork{}
		for _, c := range p.a.containersAsAttached() {
			if network := c.podNetwork.Load(); network != nil {
				sources[network.address], latest[network.address] = c, network
			}
		}
		now := bridgeElements{
			pods: map[podPair]struct{}{}, storage: map[storageForward]struct{}{},
			containers: map[netip.Addr]struct{}{}, hardware: map[hardwareAddress]struct{}{},
		}
		for address, c := range sources {
			now.containers[address], now.hardware[latest[address].hardware] = struct{}{}, struct{}{}
			for destination := range latest[address].storage {
				now.storage[storageForward{container: address, destination: destination}] = struct{}{}
			}
			for pod := range reached[c.id] {
				now.pods[podPair{container: address, pod: pod}] = struct{}{}
			}
		}
		err := p.a.traffic.apply(ctx)
		if err == nil && p.filter != nil {
			err = p.redirectToCurrentProgram()
		}
		if err == nil && p.filter != nil {
			err = p.filter.redirect(now)
		}
		if ctx.Err() == nil {
			behind = failed("updating the bridge table failed", err)
		}
		if err == nil && p.filter != nil {
			behind = failed("updating the egress counters failed", p.filter.count(sources))
		}
		p.mu.Lock()
		first := err == nil && networks != nil && p.redirected == nil
		if err == nil {
			p.redirected = networks
		}
		p.mu.Unlock()
		if first {
			close(p.networked)
		}
		if err == nil && networks != named {
			named = networks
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

func (p *podEndpoint) redirectToCurrentProgram() error {
	port, runs := p.a.traffic.port()
	if !runs {
		return errors.New("no traffic program takes the containers' connections")
	}
	if p.filter.port == port {
		return nil
	}
	return p.filter.redirectTo(port)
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
