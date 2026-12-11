package agent

import (
	"errors"
	"fmt"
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

	podSetID       = 1
	containerSetID = 4
	// IPS_DST_NAT: the connection's destination was rewritten.
	destinationRewritten = 1 << 5
)

// podPair is a container's address and the address of a pod it reaches.
type podPair struct{ container, pod netip.Addr }

func (p podPair) key() []byte {
	container, pod := p.container.As4(), p.pod.As4()
	return append(container[:], pod[:]...)
}

func addressKey(address netip.Addr) []byte { return address.AsSlice() }

type bridgeFilter struct {
	table *nftables.Table
	pods  *nftables.Set
	held  map[podPair]struct{}
	// The agent's containers are kept from the host by address: on a joined
	// machine its owner's containers share the bridge and keep their network.
	containers *nftables.Set
	kept       map[netip.Addr]struct{}
	unreached  *nftables.Chain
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
	pairs, err := nftables.ConcatSetType(nftables.TypeIPAddr, nftables.TypeIPAddr)
	if err != nil {
		return nil, fmt.Errorf("type the pod address set: %w", err)
	}
	pods := &nftables.Set{Table: table, Name: "pods", KeyType: pairs, Concatenation: true, ID: podSetID}
	if err := conn.AddSet(pods, nil); err != nil {
		return nil, fmt.Errorf("add the pod address set: %w", err)
	}
	containers := &nftables.Set{Table: table, Name: "containers", KeyType: nftables.TypeIPAddr, ID: containerSetID}
	if err := conn.AddSet(containers, nil); err != nil {
		return nil, fmt.Errorf("add the container address set: %w", err)
	}
	from := func(bridge string) []expr.Any { return inputDevice(expr.CmpOpEq, bridge) }
	guarded := append(from(workloads.device),
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 4},
		&expr.Lookup{SourceRegister: 1, SetName: containers.Name, SetID: containers.ID},
	)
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
	// The source and destination addresses lie side by side in the header
	// and are read as one key.
	rule(redirect, from(workloads.device), tcp, []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 8},
		&expr.Lookup{SourceRegister: 1, SetName: pods.Name, SetID: pods.ID},
		&expr.Immediate{Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
		&expr.Redir{RegisterProtoMin: 1, RegisterProtoMax: 1, Flags: unix.NF_NAT_RANGE_PROTO_SPECIFIED},
	})
	dropped := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	// A reset is sent where every kernel allows one, after routing.
	refused := []expr.Any{&expr.Reject{Type: unix.NFT_REJECT_TCP_RST}}
	bridges := append([]containerBridge{workloads}, builds...)
	if fleet {
		drop := conn.AddChain(&nftables.Chain{
			Name: "drop", Table: table, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityFilter,
		})
		for _, bridge := range bridges {
			for _, port := range []uint16{hostproto.VolumePeerPort, hostproto.PodPort} {
				rule(drop, from(bridge.device), tcp, []expr.Any{
					&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: tcpDestinationOffset, Len: 2},
					&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
				}, dropped)
			}
		}
	}
	// A pod address the table does not redirect has no pod behind it for
	// the container that asks.
	unreached := conn.AddChain(&nftables.Chain{Name: "unreached", Table: table})
	rule(unreached, tcp, refused)
	rule(unreached, dropped)
	// The host serves a container one thing over the network: the pod
	// listener, to connections the host itself redirected, by this table or
	// the next agent's beside it. A reply to what the host opened is not
	// the container reaching it.
	served := conn.AddChain(&nftables.Chain{Name: "served", Table: table})
	accepted := []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}}
	rule(served, conntrack(expr.CtKeySTATE, expr.CtStateBitESTABLISHED|expr.CtStateBitRELATED), accepted)
	rule(served, tcp, conntrack(expr.CtKeySTATUS, destinationRewritten), accepted)
	rule(served, tcp, refused)
	rule(served, dropped)
	host := conn.AddChain(&nftables.Chain{
		Name: "host", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookInput, Priority: nftables.ChainPriorityFilter,
	})
	forwarded := conn.AddChain(&nftables.Chain{
		Name: "forwarded", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter,
	})
	toUnreached := []expr.Any{&expr.Verdict{Kind: expr.VerdictJump, Chain: unreached.Name}}
	for _, bridge := range bridges {
		rule(host, from(bridge.device), toPods, toUnreached)
		rule(forwarded, from(bridge.device), toPods, toUnreached)
	}
	toServed := []expr.Any{&expr.Verdict{Kind: expr.VerdictJump, Chain: served.Name}}
	rule(host, guarded, toServed)
	for _, bridge := range builds {
		rule(host, from(bridge.device), toServed)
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
	return &bridgeFilter{
		table: table, pods: pods, held: map[podPair]struct{}{}, containers: containers, kept: map[netip.Addr]struct{}{}, unreached: unreached,
		egress: egressCounters{
			set: egress, storage: storage, counting: map[string]egressCounter{}, excluded: map[netip.Addr]struct{}{}, named: make(chan struct{}, 1),
		},
	}, nil
}

// removeStaleTables removes the tables of agents that are gone. Such a table
// keeps its agent's containers from the host, so it goes only once the agent
// that adopted them keeps them itself.
func removeStaleTables() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	// One batch removes every stale table. It fails as a whole when another
	// agent starting beside this one removed one of them first, so it is
	// tried again on what is then left.
	for range staleTableRounds {
		stale := 0
		for _, family := range []nftables.TableFamily{nftables.TableFamilyIPv4, nftables.TableFamilyBridge} {
			tables, err := conn.ListTablesOfFamily(family)
			if err != nil {
				return fmt.Errorf("list netfilter tables: %w", err)
			}
			for _, other := range tables {
				if owner, ok := strings.CutPrefix(other.Name, bridgeTablePrefix); ok && !processRuns(owner) {
					conn.DelTable(other)
					stale++
				}
			}
		}
		if stale == 0 {
			return nil
		}
		if err := conn.Flush(); err == nil {
			return nil
		} else if !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove the bridge tables of agents that are gone: %w", err)
		}
	}
	return nil
}

func conntrack(key expr.CtKey, bits uint32) []expr.Any {
	return []expr.Any{
		&expr.Ct{Register: 1, Key: key},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binaryutil.NativeEndian.PutUint32(bits), Xor: make([]byte, 4)},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: make([]byte, 4)},
	}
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

// redirect makes the table redirect exactly pods and keep exactly containers
// from the host.
func (f *bridgeFilter) redirect(pods map[podPair]struct{}, containers map[netip.Addr]struct{}) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	redirected, err := replaceElements(conn, f.pods, f.held, pods, podPair.key)
	if err != nil {
		return err
	}
	kept, err := replaceElements(conn, f.containers, f.kept, containers, addressKey)
	if err != nil {
		return err
	}
	if !redirected && !kept {
		return nil
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("update the bridge table's addresses: %w", err)
	}
	f.held, f.kept = pods, containers
	return nil
}

func replaceElements[K comparable](conn *nftables.Conn, set *nftables.Set, before, now map[K]struct{}, key func(K) []byte) (bool, error) {
	var added, removed []nftables.SetElement
	for element := range now {
		if _, ok := before[element]; !ok {
			added = append(added, nftables.SetElement{Key: key(element)})
		}
	}
	for element := range before {
		if _, ok := now[element]; !ok {
			removed = append(removed, nftables.SetElement{Key: key(element)})
		}
	}
	if len(removed) > 0 {
		if err := conn.SetDeleteElements(set, removed); err != nil {
			return false, fmt.Errorf("remove addresses from the %s set: %w", set.Name, err)
		}
	}
	if len(added) > 0 {
		if err := conn.SetAddElements(set, added); err != nil {
			return false, fmt.Errorf("add addresses to the %s set: %w", set.Name, err)
		}
	}
	return len(added)+len(removed) > 0, nil
}

// redirectNothing is the table of an agent that is away. Its containers run
// on, so those kept from the host stay kept, and a connection to a pod waits
// unanswered for the next agent instead of being refused.
func (f *bridgeFilter) redirectNothing() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	conn.FlushSet(f.pods)
	conn.FlushChain(f.unreached)
	addRule(conn, f.unreached, []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}})
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("empty the pod addresses: %w", err)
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
