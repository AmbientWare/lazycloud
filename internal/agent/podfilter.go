package agent

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	ipv4SourceOffset      = 12
	ipv4DestinationOffset = 16
	tcpDestinationOffset  = 2

	bridgeTablePrefix = "lazycloud-bridge-"
	staleTableRounds  = 8
)

type bridgeFilter struct {
	table      *nftables.Table
	containers *nftables.Set
	held       map[netip.Addr]*podNetwork
	egress     egressCounters
}

func installBridgeFilter(workloads containerBridge, builds []containerBridge, port uint16, fleet bool) (*bridgeFilter, error) {
	conn, err := nftables.New()
	if err != nil {
		return nil, fmt.Errorf("open netfilter: %w", err)
	}
	started, ok := processStart(os.Getpid())
	if !ok {
		return nil, errors.New("read this process's start time")
	}
	name := fmt.Sprintf("%s%d-%d-%s", bridgeTablePrefix, os.Getpid(), started, uuid.NewString()[:8])
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: name})
	// An ID tells the sets of one batch apart. Naming it here keeps the
	// library from taking one from a counter it shares, unguarded, between
	// every agent in the process.
	containers := &nftables.Set{Table: table, Name: "containers", KeyType: nftables.TypeIPAddr, ID: 1}
	if err := conn.AddSet(containers, nil); err != nil {
		return nil, fmt.Errorf("add the container address set: %w", err)
	}
	from := func(bridge string) []expr.Any { return inputDevice(expr.CmpOpEq, bridge) }
	toPods := in(ipv4DestinationOffset, hostproto.PodAddresses())
	tcp := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
	}
	rule := func(chain *nftables.Chain, parts ...[]expr.Any) { addRule(conn, chain, parts...) }
	redirect := conn.AddChain(&nftables.Chain{
		Name: "redirect", Table: table, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest,
	})
	rule(redirect, from(workloads.device), tcp, []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 4},
		&expr.Lookup{SourceRegister: 1, SetName: containers.Name, SetID: containers.ID},
	}, toPods, []expr.Any{
		&expr.Immediate{Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
		&expr.Redir{RegisterProtoMin: 1, RegisterProtoMax: 1, Flags: unix.NF_NAT_RANGE_PROTO_SPECIFIED},
	})
	drop := conn.AddChain(&nftables.Chain{
		Name: "drop", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityFilter,
	})
	dropped := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	bridges := append([]containerBridge{workloads}, builds...)
	for _, bridge := range bridges {
		rule(drop, from(bridge.device), toPods, dropped)
		if !fleet {
			continue
		}
		for _, port := range []uint16{hostproto.VolumePeerPort, hostproto.PodPort} {
			rule(drop, from(bridge.device), tcp, []expr.Any{
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: tcpDestinationOffset, Len: 2},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
			}, dropped)
		}
	}
	// What the host itself sends into a bridge passes this hook and what
	// the bridge forwards between its ports does not. A packet here from a
	// container's address is one the host routed for it, which a container
	// that builds its own frames sends by way of the gateway.
	routed := conn.AddChain(&nftables.Chain{
		Name: "routed", Table: conn.AddTable(&nftables.Table{Family: nftables.TableFamilyBridge, Name: name}), Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityFilter,
	})
	ipv4 := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyPROTOCOL, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
	}
	for _, source := range bridges {
		gateway := source.gateway.As4()
		notTheHost := []expr.Any{
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 4},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: gateway[:]},
		}
		for _, destination := range bridges {
			rule(routed, ipv4, in(ipv4SourceOffset, source.subnet), notTheHost, in(ipv4DestinationOffset, destination.subnet), dropped)
		}
	}
	private, err := privateDestinations(bridges)
	if err != nil {
		return nil, err
	}
	egress, storage, err := addEgressCount(conn, table, workloads, private)
	if err != nil {
		return nil, err
	}
	if err := conn.Flush(); err != nil {
		return nil, fmt.Errorf("install the bridge table: %w", err)
	}
	// One batch removes every stale table. It fails as a whole when another
	// agent starting beside this one removed one of them first, so it is
	// tried again on what is then left.
	for range staleTableRounds {
		stale := 0
		for _, family := range []nftables.TableFamily{nftables.TableFamilyIPv4, nftables.TableFamilyBridge} {
			tables, err := conn.ListTablesOfFamily(family)
			if err != nil {
				return nil, fmt.Errorf("list netfilter tables: %w", err)
			}
			for _, other := range tables {
				if owner, ok := strings.CutPrefix(other.Name, bridgeTablePrefix); ok && !processRuns(owner) {
					conn.DelTable(other)
					stale++
				}
			}
		}
		if stale == 0 {
			break
		}
		if err := conn.Flush(); err == nil {
			break
		} else if !errors.Is(err, unix.ENOENT) {
			return nil, fmt.Errorf("remove the bridge tables of agents that are gone: %w", err)
		}
	}
	return &bridgeFilter{
		table: table, containers: containers, held: map[netip.Addr]*podNetwork{},
		egress: egressCounters{set: egress, storage: storage, counting: map[string]egressCounter{}, excluded: map[netip.Addr]struct{}{}},
	}, nil
}

func addRule(conn *nftables.Conn, chain *nftables.Chain, parts ...[]expr.Any) {
	var exprs []expr.Any
	for _, part := range parts {
		exprs = append(exprs, part...)
	}
	conn.AddRule(&nftables.Rule{Table: chain.Table, Chain: chain, Exprs: exprs})
}

func inputDevice(op expr.CmpOp, name string) []expr.Any {
	device := make([]byte, unix.IFNAMSIZ)
	copy(device, name)
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
		&expr.Cmp{Op: op, Register: 1, Data: device},
	}
}

func in(offset uint32, subnet netip.Prefix) []expr.Any {
	base := subnet.Masked().Addr().As4()
	mask := netip.PrefixFrom(netip.AddrFrom4([4]byte{255, 255, 255, 255}), subnet.Bits()).Masked().Addr().As4()
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: 4},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask[:], Xor: make([]byte, 4)},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: base[:]},
	}
}

func (f *bridgeFilter) redirect(containers map[netip.Addr]*podNetwork) error {
	var added, removed []nftables.SetElement
	for address := range containers {
		if _, ok := f.held[address]; !ok {
			added = append(added, nftables.SetElement{Key: address.AsSlice()})
		}
	}
	for address := range f.held {
		if _, ok := containers[address]; !ok {
			removed = append(removed, nftables.SetElement{Key: address.AsSlice()})
		}
	}
	if len(added)+len(removed) == 0 {
		return nil
	}
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	if len(removed) > 0 {
		if err := conn.SetDeleteElements(f.containers, removed); err != nil {
			return fmt.Errorf("remove container addresses: %w", err)
		}
	}
	if len(added) > 0 {
		if err := conn.SetAddElements(f.containers, added); err != nil {
			return fmt.Errorf("add container addresses: %w", err)
		}
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("update the container addresses: %w", err)
	}
	f.held = maps.Clone(containers)
	return nil
}

func (f *bridgeFilter) redirectNothing() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	conn.FlushSet(f.containers)
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("empty the container addresses: %w", err)
	}
	return nil
}

func processRuns(owner string) bool {
	parts := strings.Split(owner, "-")
	if len(parts) != 3 {
		return false
	}
	pid, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	started, ok := processStart(pid)
	return ok && strconv.FormatUint(started, 10) == parts[1]
}

func processStart(pid int) (uint64, bool) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// The command may itself hold spaces and parentheses; the fields
	// after it start at the state, and the start time is the 20th.
	at := strings.LastIndex(string(stat), ") ")
	if at < 0 {
		return 0, false
	}
	rest := string(stat)[at+2:]
	fields := strings.Fields(rest)
	if len(fields) < 20 {
		return 0, false
	}
	started, err := strconv.ParseUint(fields[19], 10, 64)
	return started, err == nil
}
