package agent

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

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
	maxFinalEgressCounts = 4096
	maxStorageHosts      = 16
	maxStorageAddresses  = 1 << 16
	storageResolveEvery  = 5 * time.Second
	storageResolveLimit  = 2 * time.Second
)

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
	set     *nftables.Set
	storage *nftables.Set
	// excluded is storage's elements, read and written under the filter's
	// installs.
	excluded map[netip.Addr]struct{}
	named    chan struct{}

	mu       sync.Mutex
	counting map[string]egressCounter
	finals   []*hostproto.EgressCounter
	// storageHosts is where the server says the platform's storage answers.
	storageHosts []string
}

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

// Traffic the host routes for a container passes the forward
// hook before Docker masquerades it, so its source is still the
// container's address; what a container sends the host itself, such as pod
// connections and the edge's tunnels, does not pass it.
func (f *bridgeFilter) queueEgressCount(conn *nftables.Conn, table *nftables.Table, private []netip.Prefix) error {
	counted := &nftables.Set{
		Table: table, Name: "egress", ID: egressCounterSetID,
		KeyType: nftables.TypeIPAddr, DataType: nftables.TypeVerdict, IsMap: true,
	}
	if err := conn.AddSet(counted, nil); err != nil {
		return fmt.Errorf("add the egress counter map: %w", err)
	}
	storage := &nftables.Set{Table: table, Name: "storage", ID: storageSetID, KeyType: nftables.TypeIPAddr}
	excluded := make([]nftables.SetElement, 0, len(f.egress.excluded))
	for address := range f.egress.excluded {
		excluded = append(excluded, nftables.SetElement{Key: address.AsSlice()})
	}
	if err := conn.AddSet(storage, excluded); err != nil {
		return fmt.Errorf("add the storage address set: %w", err)
	}
	accept := nftables.ChainPolicyAccept
	chain := conn.AddChain(&nftables.Chain{
		Name: "egress", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter, Policy: &accept,
	})
	back := []expr.Any{&expr.Verdict{Kind: expr.VerdictReturn}}
	addRule(conn, chain, inputDevice(expr.CmpOpNeq, f.workloads.device), back)
	for _, prefix := range private {
		addRule(conn, chain, in(ipv4DestinationOffset, prefix), back)
	}
	addRule(conn, chain, []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4DestinationOffset, Len: 4},
		&expr.Lookup{SourceRegister: 1, SetName: storage.Name, SetID: storage.ID},
	}, back)
	addRule(conn, chain, []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 4},
		&expr.Lookup{SourceRegister: 1, SetName: counted.Name, SetID: counted.ID, IsDestRegSet: true},
	})
	f.egress.set, f.egress.storage = counted, storage
	return nil
}

// excludeStorage stops counting what containers send to addresses, which
// the platform's own object storage answers at. They stay excluded while
// the agent runs: a name's addresses rotate, and a container may still hold
// one the name no longer gives.
func (f *bridgeFilter) excludeStorage(addresses []netip.Addr) error {
	f.installs.Lock()
	defer f.installs.Unlock()
	e := &f.egress
	var added []nftables.SetElement
	for _, address := range addresses {
		address = address.Unmap()
		if _, ok := e.excluded[address]; !ok && address.Is4() && len(e.excluded)+len(added) < maxStorageAddresses {
			added = append(added, nftables.SetElement{Key: address.AsSlice()})
		}
	}
	if len(added) == 0 {
		return nil
	}
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	if err := conn.SetAddElements(e.storage, added); err != nil {
		return fmt.Errorf("add storage addresses: %w", err)
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("update the storage addresses: %w", err)
	}
	for _, element := range added {
		e.excluded[netip.AddrFrom4([4]byte(element.Key))] = struct{}{}
	}
	return nil
}

// nameStorage replaces the host names the platform's storage answers at.
func (a *Agent) nameStorage(hosts []string) {
	filter := a.pods.filter
	if filter == nil {
		return
	}
	hosts = slices.Compact(slices.Sorted(slices.Values(hosts)))
	hosts = hosts[:min(len(hosts), maxStorageHosts)]
	e := &filter.egress
	e.mu.Lock()
	changed := !slices.Equal(e.storageHosts, hosts)
	e.storageHosts = hosts
	e.mu.Unlock()
	if changed {
		signal(e.named)
	}
}

// watchStorage resolves the names the platform's storage answers at and
// leaves those addresses out of the egress count. A container sending to them
// is writing to the platform, as a volume write does.
func (a *Agent) watchStorage(ctx context.Context) {
	filter := a.pods.filter
	if filter == nil {
		return
	}
	e := &filter.egress
	ticker := time.NewTicker(storageResolveEvery)
	defer ticker.Stop()
	for {
		e.mu.Lock()
		hosts := e.storageHosts
		e.mu.Unlock()
		for _, host := range hosts {
			lookup, cancel := context.WithTimeout(ctx, storageResolveLimit)
			addresses, err := net.DefaultResolver.LookupNetIP(lookup, "ip4", host)
			cancel()
			if err == nil {
				err = filter.excludeStorage(addresses)
			}
			if err != nil && ctx.Err() == nil {
				a.log.Warn("the egress count still holds what containers send to storage", "host", host, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-e.named:
		case <-ticker.C:
		}
	}
}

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
	var gone []string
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
		gone = append(gone, id)
	}
	// The kernel refuses to delete a chain a map element still jumps to, so
	// the batch removes the elements first.
	if len(removed) > 0 {
		if err := conn.SetDeleteElements(e.set, removed); err != nil {
			return fmt.Errorf("remove egress counters: %w", err)
		}
	}
	for _, id := range gone {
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
