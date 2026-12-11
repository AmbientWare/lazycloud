package supervisor

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

const (
	policyTable = "lazycloud"
	sourceTable = "lazycloud-source"
)

const maxAllowedRanges = 10

const (
	etherSourceOffset   = 6
	etherTypeOffset     = 12
	ethernetHeaderBytes = 14
	arpHardwareOffset   = ethernetHeaderBytes + 8
	arpSenderOffset     = ethernetHeaderBytes + 14
	ipv4SourceOffset    = ethernetHeaderBytes + 12
	ipv4DestOffset      = ethernetHeaderBytes + 16
	ipv6SourceOffset    = ethernetHeaderBytes + 8
	ipv6DestOffset      = ethernetHeaderBytes + 24
	hardwareBytes       = 6
)

// NetworkRules is the argument of `supervisor netfilter`.
type NetworkRules struct {
	// Interfaces are the hardware addresses the container's interfaces were
	// given. Only those interfaces are filtered: any other in the namespace
	// is one the container made itself, behind them.
	Interfaces []string `json:"interfaces"`
	// Policy replaces the destination policy. Absent leaves it as it is.
	Policy *NetworkPolicy `json:"policy,omitempty"`
	// Sources replaces the source pin: frames leave only from these
	// addresses and from the interface's given hardware address. Absent
	// leaves the pin as it is; empty removes it.
	Sources *[]string `json:"sources,omitempty"`
}

// NetworkPolicy drops all egress but ARP when it blocks; an allow list
// permits only those ranges and wins over block.
type NetworkPolicy struct {
	Block bool     `json:"block"`
	Allow []string `json:"allow"`
	// Platform ranges are the platform's own paths, which a container held
	// to an allow list reaches without listing them. A container that only
	// blocks reaches none.
	Platform []string `json:"platform,omitempty"`
}

// ApplyNetworkRules installs rules as netdev egress filters on the
// container's interfaces in the current network namespace, replacing each
// table it names in one transaction.
func ApplyNetworkRules(raw string) error {
	var rules NetworkRules
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&rules); err != nil {
		return fmt.Errorf("parse the network rules: %w", err)
	}
	devices, err := devicesOf(rules.Interfaces)
	if err != nil {
		return err
	}
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netlink: %w", err)
	}
	if policy := rules.Policy; policy != nil {
		if len(policy.Allow) > maxAllowedRanges {
			return fmt.Errorf("the allow list has %d ranges; at most %d are allowed", len(policy.Allow), maxAllowedRanges)
		}
		allowed, err := parseRanges("allow-list", policy.Allow)
		if err != nil {
			return err
		}
		if len(allowed) > 0 {
			platform, err := parseRanges("platform", policy.Platform)
			if err != nil {
				return err
			}
			allowed = append(allowed, platform...)
		}
		if table := replaceTable(conn, policyTable, policy.Block || len(allowed) > 0); table != nil {
			for _, device := range devices {
				addPolicyRules(addEgressChain(conn, table, device.Name), allowed)
			}
		}
	}
	if rules.Sources != nil {
		sources := make([]netip.Addr, 0, len(*rules.Sources))
		for _, source := range *rules.Sources {
			addr, err := netip.ParseAddr(source)
			if err != nil {
				return fmt.Errorf("invalid source address %q: %w", source, err)
			}
			sources = append(sources, addr.Unmap())
		}
		if table := replaceTable(conn, sourceTable, len(sources) > 0); table != nil {
			for _, device := range devices {
				addSourceRules(addEgressChain(conn, table, device.Name), device.HardwareAddr, sources)
			}
		}
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("apply the network rules: %w", err)
	}
	return nil
}

func parseRanges(kind string, cidrs []string) ([]netip.Prefix, error) {
	ranges := make([]netip.Prefix, 0, len(cidrs))
	for _, cidr := range cidrs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, fmt.Errorf("invalid %s range %q: %w", kind, cidr, err)
		}
		ranges = append(ranges, prefix.Masked())
	}
	return ranges, nil
}

func devicesOf(hardware []string) ([]net.Interface, error) {
	if len(hardware) == 0 {
		return nil, errors.New("the rules name no interface")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	devices := make([]net.Interface, 0, len(hardware))
	for _, text := range hardware {
		address, err := net.ParseMAC(text)
		if err != nil {
			return nil, fmt.Errorf("invalid interface address %q: %w", text, err)
		}
		found := slices.IndexFunc(ifaces, func(iface net.Interface) bool { return bytes.Equal(iface.HardwareAddr, address) })
		if found < 0 {
			return nil, fmt.Errorf("no interface holds %s", text)
		}
		devices = append(devices, ifaces[found])
	}
	return devices, nil
}

// Adding first makes the delete succeed whether or not the table exists; the
// batch applies atomically.
func replaceTable(conn *nftables.Conn, name string, keep bool) *nftables.Table {
	table := &nftables.Table{Family: nftables.TableFamilyNetdev, Name: name}
	conn.AddTable(table)
	conn.DelTable(table)
	if !keep {
		return nil
	}
	return conn.AddTable(table)
}

// Rules read the frame itself rather than the packet's protocol metadata,
// which a raw socket sets freely; anything not Ethernet-framed IPv4, IPv6 or
// ARP, such as a VLAN tag, matches none.
func addEgressChain(conn *nftables.Conn, table *nftables.Table, device string) func(matches ...[]expr.Any) {
	drop := nftables.ChainPolicyDrop
	chain := conn.AddChain(&nftables.Chain{
		Name: "egress-" + device, Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookEgress, Priority: nftables.ChainPriorityFilter, Policy: &drop, Device: device,
	})
	return func(matches ...[]expr.Any) {
		exprs := append(slices.Concat(matches...), &expr.Verdict{Kind: expr.VerdictAccept})
		conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
	}
}

func bytesAt(offset, length uint32, want []byte) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: offset, Len: length},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: want},
	}
}

func etherType(kind uint16) []expr.Any {
	return bytesAt(etherTypeOffset, 2, binary.BigEndian.AppendUint16(nil, kind))
}

func addPolicyRules(accept func(...[]expr.Any), allowed []netip.Prefix) {
	accept(etherType(unix.ETH_P_ARP))
	for _, prefix := range allowed {
		kind, offset, length := uint16(unix.ETH_P_IP), uint32(ipv4DestOffset), uint32(net.IPv4len)
		if prefix.Addr().Is6() {
			kind, offset, length = unix.ETH_P_IPV6, ipv6DestOffset, net.IPv6len
		}
		addr := prefix.Addr().AsSlice()
		accept(etherType(kind), []expr.Any{
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: offset, Len: length},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: length, Mask: net.CIDRMask(prefix.Bits(), len(addr)*8), Xor: make([]byte, len(addr))},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: addr},
		})
	}
}

func addSourceRules(accept func(...[]expr.Any), hardware net.HardwareAddr, sources []netip.Addr) {
	from := bytesAt(etherSourceOffset, hardwareBytes, hardware)
	for _, source := range sources {
		if source.Is6() {
			accept(from, etherType(unix.ETH_P_IPV6), bytesAt(ipv6SourceOffset, net.IPv6len, source.AsSlice()))
			continue
		}
		accept(from, etherType(unix.ETH_P_IP), bytesAt(ipv4SourceOffset, net.IPv4len, source.AsSlice()))
		accept(from, etherType(unix.ETH_P_ARP), bytesAt(arpHardwareOffset, hardwareBytes, hardware), bytesAt(arpSenderOffset, net.IPv4len, source.AsSlice()))
	}
}
