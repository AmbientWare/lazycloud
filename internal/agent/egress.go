package agent

import (
	"fmt"
	"net/netip"
	"strings"
	"sync"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/google/uuid"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	egressPrefix         = "egress-"
	shortestHostNetwork  = 8
	egressCounterSetID   = 2
	maxFinalEgressCounts = 4096
)

// fleetPrivateRanges are destinations that never leave the fleet's private
// networks: this network, the private and shared ranges, loopback,
// link-local (instance metadata), multicast and reserved.
func fleetPrivateRanges() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
}

type egressCounter struct {
	id      uuid.UUID
	address netip.Addr
}

type egressCounters struct {
	set *nftables.Set

	mu       sync.Mutex
	counting map[string]egressCounter
	finals   []*hostproto.EgressCounter
}

// privateDestinations adds the networks of the host's own interfaces, which
// hold its subnet of the cloud network and its bridges, to the ranges that
// are always private.
func privateDestinations(bridges []containerBridge) ([]netip.Prefix, error) {
	out := append([]netip.Prefix{hostproto.PodAddresses()}, fleetPrivateRanges()...)
	for _, bridge := range bridges {
		out = append(out, bridge.subnet)
	}
	addresses, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil, fmt.Errorf("list the host's addresses: %w", err)
	}
	for _, address := range addresses {
		if address.IPNet == nil {
			continue
		}
		ip, ok := netip.AddrFromSlice(address.IP.To4())
		bits, _ := address.Mask.Size()
		if ok && bits >= shortestHostNetwork {
			out = append(out, netip.PrefixFrom(ip, bits).Masked())
		}
	}
	return out, nil
}

// addEgressCount counts what each workload container sends past the private
// destinations. Traffic the host routes for a container passes the forward
// hook before Docker masquerades it, so its source is still the
// container's address; what a container sends the host itself, such as pod
// connections and the edge's tunnels, does not pass it.
func addEgressCount(conn *nftables.Conn, table *nftables.Table, workloads containerBridge, private []netip.Prefix) (*nftables.Set, error) {
	counted := &nftables.Set{
		Table: table, Name: "egress", ID: egressCounterSetID,
		KeyType: nftables.TypeIPAddr, DataType: nftables.TypeVerdict, IsMap: true,
	}
	if err := conn.AddSet(counted, nil); err != nil {
		return nil, fmt.Errorf("add the egress counter map: %w", err)
	}
	accept := nftables.ChainPolicyAccept
	chain := conn.AddChain(&nftables.Chain{
		Name: "egress", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter, Policy: &accept,
	})
	back := []expr.Any{&expr.Verdict{Kind: expr.VerdictReturn}}
	addRule(conn, chain, inputDevice(expr.CmpOpNeq, workloads.device), back)
	for _, prefix := range private {
		addRule(conn, chain, in(ipv4DestinationOffset, prefix), back)
	}
	addRule(conn, chain, []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 4},
		&expr.Lookup{SourceRegister: 1, SetName: counted.Name, SetID: counted.ID, IsDestRegSet: true},
	})
	return counted, nil
}

// count gives each container in sources a counter of its own and removes
// those of containers no longer there, keeping their last totals to report.
func (f *bridgeFilter) count(sources map[netip.Addr]*container) error {
	e := &f.egress
	e.mu.Lock()
	counting := make(map[string]egressCounter, len(e.counting))
	for id, counter := range e.counting {
		counting[id] = counter
	}
	e.mu.Unlock()
	want := make(map[string]netip.Addr, len(sources))
	for address, c := range sources {
		want[c.id] = address
	}
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	var removed, added []nftables.SetElement
	var finals []*hostproto.EgressCounter
	next := make(map[string]egressCounter, len(want))
	for id, counter := range counting {
		address, ok := want[id]
		if ok && address == counter.address {
			next[id] = counter
			continue
		}
		removed = append(removed, nftables.SetElement{Key: counter.address.AsSlice()})
		if ok {
			counter.address = address
			next[id] = counter
			added = append(added, jumpTo(id, address))
			continue
		}
		final, err := conn.GetObject(&nftables.CounterObj{Table: f.table, Name: egressPrefix + id})
		if total, isCounter := final.(*nftables.CounterObj); err == nil && isCounter {
			finals = append(finals, &hostproto.EgressCounter{ContainerId: id, CounterId: counter.id.String(), Bytes: total.Bytes})
		}
		chain := &nftables.Chain{Name: egressPrefix + id, Table: f.table}
		conn.FlushChain(chain)
		conn.DelChain(chain)
		conn.DeleteObject(&nftables.CounterObj{Table: f.table, Name: egressPrefix + id})
	}
	for id, address := range want {
		if _, ok := counting[id]; ok {
			continue
		}
		counterID, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("name an egress counter: %w", err)
		}
		conn.AddObj(&nftables.CounterObj{Table: f.table, Name: egressPrefix + id})
		chain := conn.AddChain(&nftables.Chain{Name: egressPrefix + id, Table: f.table})
		addRule(conn, chain, []expr.Any{&expr.Objref{Type: unix.NFT_OBJECT_COUNTER, Name: egressPrefix + id}})
		added = append(added, jumpTo(id, address))
		next[id] = egressCounter{id: counterID, address: address}
	}
	if len(removed) > 0 {
		if err := conn.SetDeleteElements(e.set, removed); err != nil {
			return fmt.Errorf("remove egress counters: %w", err)
		}
	}
	if len(added) > 0 {
		if err := conn.SetAddElements(e.set, added); err != nil {
			return fmt.Errorf("add egress counters: %w", err)
		}
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("update the egress counters: %w", err)
	}
	e.mu.Lock()
	e.counting = next
	e.finals = append(e.finals, finals...)
	if over := len(e.finals) - maxFinalEgressCounts; over > 0 {
		e.finals = e.finals[over:]
	}
	e.mu.Unlock()
	return nil
}

func jumpTo(id string, address netip.Addr) nftables.SetElement {
	return nftables.SetElement{
		Key:         address.AsSlice(),
		VerdictData: &expr.Verdict{Kind: expr.VerdictJump, Chain: egressPrefix + id},
	}
}

// egressTotals reads every counter's total in one dump and takes the last
// totals of removed counters.
func (f *bridgeFilter) egressTotals() ([]*hostproto.EgressCounter, error) {
	conn, err := nftables.New()
	if err != nil {
		return nil, fmt.Errorf("open netfilter: %w", err)
	}
	objects, err := conn.GetObjects(f.table)
	if err != nil {
		return nil, fmt.Errorf("read the egress counters: %w", err)
	}
	e := &f.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.finals
	e.finals = nil
	for _, object := range objects {
		total, ok := object.(*nftables.CounterObj)
		if !ok {
			continue
		}
		id, ok := strings.CutPrefix(total.Name, egressPrefix)
		if !ok {
			continue
		}
		if counter, ok := e.counting[id]; ok {
			out = append(out, &hostproto.EgressCounter{ContainerId: id, CounterId: counter.id.String(), Bytes: total.Bytes})
		}
	}
	return out, nil
}
