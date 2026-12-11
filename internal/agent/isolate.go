package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"

	"github.com/moby/moby/client"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const linkDumps = 8

type containerEndpoint struct {
	network   string
	hardware  net.HardwareAddr
	address   netip.Addr
	addresses []netip.Addr
	namespace string
	hosts     string
}

func (c *container) endpoint(ctx context.Context) (*containerEndpoint, error) {
	if known := c.networkEndpoint.Load(); known != nil {
		return known, nil
	}
	name := c.networkTarget()
	inspect, err := c.a.docker.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspect %s for its network: %w", name, err)
	}
	settings := inspect.Container.NetworkSettings
	if settings == nil || len(settings.Networks) != 1 {
		return nil, fmt.Errorf("container %s is not on exactly one network", name)
	}
	found := &containerEndpoint{namespace: settings.SandboxKey, hosts: inspect.Container.HostsPath}
	for network, endpoint := range settings.Networks {
		found.network, found.hardware, found.address = network, net.HardwareAddr(endpoint.MacAddress), endpoint.IPAddress
		found.addresses = []netip.Addr{endpoint.IPAddress}
		if endpoint.GlobalIPv6Address.IsValid() {
			found.addresses = append(found.addresses, endpoint.GlobalIPv6Address)
		}
	}
	if len(found.hardware) != len(hardwareAddress{}) || !found.address.Is4() || found.namespace == "" || found.hosts == "" {
		return nil, fmt.Errorf("container %s has no hardware address, IPv4 address, network namespace or hosts file", name)
	}
	c.networkEndpoint.Store(found)
	return found, nil
}

func (a *Agent) isolate(ctx context.Context, c *container) error {
	endpoint, err := c.endpoint(ctx)
	if err != nil {
		return err
	}
	port, err := bridgePort(endpoint.namespace)
	if err != nil {
		return fmt.Errorf("find the bridge port of %s: %w", c.id, err)
	}
	for _, setting := range []struct {
		rule string
		set  func() error
	}{
		{"exchange no frame with another container's port", func() error { return netlink.LinkSetIsolated(port, true) }},
		{"always forward the container's own address to it", func() error { return netlink.NeighSet(staticForwardingEntry(port, endpoint.hardware)) }},
		{"never learn that another address is behind it", func() error { return netlink.LinkSetLearning(port, false) }},
		{"take no copy of a frame sent to an address the bridge does not know", func() error { return netlink.LinkSetFlood(port, false) }},
	} {
		if err := setting.set(); err != nil {
			return fmt.Errorf("bridge port %s of %s must %s: %w", port.Attrs().Name, c.id, setting.rule, err)
		}
	}
	return nil
}

// staticForwardingEntry is an entry the bridge neither ages nor moves. It
// is static and not permanent, which the bridge reads as an address of the
// host's own; the kernel drops it with the port.
func staticForwardingEntry(port netlink.Link, hardware net.HardwareAddr) *netlink.Neigh {
	return &netlink.Neigh{
		LinkIndex: port.Attrs().Index, Family: unix.AF_BRIDGE, HardwareAddr: hardware,
		State: netlink.NUD_NOARP, Flags: netlink.NTF_MASTER,
	}
}

func bridgePort(path string) (netlink.Link, error) {
	namespace, err := os.Open(path) //nolint:gosec // the path Docker reports for the container
	if err != nil {
		return nil, fmt.Errorf("open the network namespace: %w", err)
	}
	defer func() { _ = namespace.Close() }()
	id, err := netlink.GetNetNsIdByFd(int(namespace.Fd()))
	if err != nil {
		return nil, fmt.Errorf("read the network namespace's id: %w", err)
	}
	if id < 0 {
		return nil, errors.New("no interface of the host leads into the network namespace")
	}
	var links []netlink.Link
	for range linkDumps {
		if links, err = netlink.LinkList(); !errors.Is(err, netlink.ErrDumpInterrupted) {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("list the host's interfaces: %w", err)
	}
	var ports []netlink.Link
	for _, link := range links {
		if attrs := link.Attrs(); attrs.NetNsID == id && attrs.MasterIndex != 0 {
			ports = append(ports, link)
		}
	}
	if len(ports) != 1 {
		return nil, fmt.Errorf("%d bridge ports lead into the network namespace, not one", len(ports))
	}
	return ports[0], nil
}
