package agent

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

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
	hardwareSourceOffset  = 6

	neighbourSolicitation  = 135
	neighbourAdvertisement = 136
	icmpv6PortUnreachable  = 4

	bridgeTablePrefix = "lazycloud-bridge-"
	staleTableRounds  = 8
	bridgeTableWatch  = time.Second

	// An ID tells the sets of one batch apart. Naming them here keeps the
	// library from taking one from a counter it shares, unguarded, between
	// every agent in the process.
	podSetID           = 1
	egressCounterSetID = 2
	storageSetID       = 3
	containerSetID     = 4
	hardwareSetID      = 5

	// IPS_DST_NAT: the connection's destination was rewritten.
	destinationRewritten = 1 << 5
	// IP_CT_DIR_REPLY: the packet answers the side that opened the connection.
	replyDirection = 1
)

// podPair is a container's address and the address of a pod it reaches.
type podPair struct{ container, pod netip.Addr }

func (p podPair) key() []byte {
	container, pod := p.container.As4(), p.pod.As4()
	return append(container[:], pod[:]...)
}

// storageForward is a container's address and a destination the platform's
// storage answers it at.
type storageForward struct {
	container   netip.Addr
	destination netip.AddrPort
}

// A port takes the first two bytes of its four in a concatenated key.
func (s storageForward) key() []byte {
	container, destination := s.container.As4(), s.destination.Addr().As4()
	key := append(container[:], destination[:]...)
	return append(append(key, binaryutil.BigEndian.PutUint16(s.destination.Port())...), 0, 0)
}

type hardwareAddress [6]byte

func (h hardwareAddress) key() []byte { return h[:] }

type bridgeFilter struct {
	name      string
	families  []nftables.TableFamily
	workloads containerBridge
	builds    []containerBridge
	port      uint16
	fleet     bool

	table     *nftables.Table
	pods      *nftables.Set
	held      map[podPair]struct{}
	storage   *nftables.Set
	forwarded map[storageForward]struct{}
	// The agent's containers are kept from the host by address: on a joined
	// machine its owner's containers share the bridge and keep their network.
	containers *nftables.Set
	kept       map[netip.Addr]struct{}
	// Over IPv6 a container also sends from a link-local address Docker does
	// not report, so it is known there by its interface's hardware address.
	hardware  *nftables.Set
	framed    map[hardwareAddress]struct{}
	unreached *nftables.Chain
	egress    egressCounters
}

// bridgeTableFamilies are the families an agent's tables are in. A kernel
// without IPv6 has no table of that family to give.
func bridgeTableFamilies() []nftables.TableFamily {
	families := []nftables.TableFamily{nftables.TableFamilyIPv4, nftables.TableFamilyBridge}
	if _, err := os.Stat("/proc/sys/net/ipv6"); err == nil {
		families = append(families, nftables.TableFamilyIPv6)
	}
	return families
}

func newBridgeFilter(name string, workloads containerBridge, builds []containerBridge, port uint16, fleet bool) *bridgeFilter {
	return &bridgeFilter{name: name, families: bridgeTableFamilies(), workloads: workloads, builds: builds, port: port, fleet: fleet}
}

func installBridgeFilter(workloads containerBridge, builds []containerBridge, port uint16, fleet bool) (*bridgeFilter, error) {
	started, ok := processStart(os.Getpid())
	if !ok {
		return nil, errors.New("read this process's start time")
	}
	name := fmt.Sprintf("%s%d-%d-%s", bridgeTablePrefix, os.Getpid(), started, uuid.NewString()[:8])
	f := newBridgeFilter(name, workloads, builds, port, fleet)
	return f, f.install()
}

// probeBridgeFilter asks the kernel for the tables an agent installs on
// workloads, under name, and leaves none of them. While the kernel takes
// them, one that lists tables may see them.
func probeBridgeFilter(name string, workloads containerBridge) error {
	f := newBridgeFilter(name, workloads, []containerBridge{workloads}, 1, true)
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	if err := f.queue(conn); err != nil {
		return err
	}
	for _, family := range f.families {
		conn.DelTable(&nftables.Table{Family: family, Name: f.name})
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("install the bridge table: %w", err)
	}
	return nil
}

// install puts the tables in place with no container in them, whether or
// not they are there already.
func (f *bridgeFilter) install() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	if err := f.queue(conn); err != nil {
		return err
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("install the bridge table: %w", err)
	}
	f.held, f.kept, f.framed = map[podPair]struct{}{}, map[netip.Addr]struct{}{}, map[hardwareAddress]struct{}{}
	f.forwarded = map[storageForward]struct{}{}
	f.egress.mu.Lock()
	f.egress.counting = map[string]egressCounter{}
	f.egress.mu.Unlock()
	return nil
}

// restore installs the tables again when one of them is gone, as after a
// firewall reload that flushes every table, and reports whether it did.
func (f *bridgeFilter) restore() (bool, error) {
	conn, err := nftables.New()
	if err != nil {
		return false, fmt.Errorf("open netfilter: %w", err)
	}
	for _, family := range f.families {
		tables, err := conn.ListTablesOfFamily(family)
		if err != nil {
			return false, fmt.Errorf("list netfilter tables: %w", err)
		}
		if !slices.ContainsFunc(tables, func(table *nftables.Table) bool { return table.Name == f.name }) {
			return true, f.install()
		}
	}
	return false, nil
}

// remove takes the tables away. An agent that is gone for good leaves none:
// Docker gives the addresses they keep to the machine's next containers.
func (f *bridgeFilter) remove() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	f.clear(conn)
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("remove the bridge table: %w", err)
	}
	return nil
}

// clear removes the tables in conn's batch. Each is added first, so the
// batch does not fail on one that is already gone.
func (f *bridgeFilter) clear(conn *nftables.Conn) {
	for _, family := range f.families {
		table := &nftables.Table{Family: family, Name: f.name}
		conn.AddTable(table)
		conn.DelTable(table)
	}
}

func (f *bridgeFilter) queue(conn *nftables.Conn) error {
	f.clear(conn)
	workloads, builds := f.workloads, f.builds
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: f.name})
	pairs, err := nftables.ConcatSetType(nftables.TypeIPAddr, nftables.TypeIPAddr)
	if err != nil {
		return fmt.Errorf("type the pod address set: %w", err)
	}
	pods := &nftables.Set{Table: table, Name: "pods", KeyType: pairs, Concatenation: true, ID: podSetID}
	if err := conn.AddSet(pods, nil); err != nil {
		return fmt.Errorf("add the pod address set: %w", err)
	}
	triples, err := nftables.ConcatSetType(nftables.TypeIPAddr, nftables.TypeIPAddr, nftables.TypeInetService)
	if err != nil {
		return fmt.Errorf("type the storage forward set: %w", err)
	}
	storage := &nftables.Set{Table: table, Name: "storage", KeyType: triples, Concatenation: true, ID: storageSetID}
	if err := conn.AddSet(storage, nil); err != nil {
		return fmt.Errorf("add the storage forward set: %w", err)
	}
	containers := &nftables.Set{Table: table, Name: "containers", KeyType: nftables.TypeIPAddr, ID: containerSetID}
	if err := conn.AddSet(containers, nil); err != nil {
		return fmt.Errorf("add the container address set: %w", err)
	}
	from := func(bridge string) []expr.Any { return inputDevice(expr.CmpOpEq, bridge) }
	guarded := append(from(workloads.device),
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 4},
		&expr.Lookup{SourceRegister: 1, SetName: containers.Name, SetID: containers.ID},
	)
	toPods := in(ipv4DestinationOffset, hostproto.PodAddresses())
	tcp := protocol(unix.IPPROTO_TCP)
	rule := func(chain *nftables.Chain, parts ...[]expr.Any) { addRule(conn, chain, parts...) }
	redirect := conn.AddChain(&nftables.Chain{
		Name: "redirect", Table: table, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest,
	})
	// The source and destination addresses lie side by side in the header
	// and are read as one key.
	addresses := &expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 8}
	toListener := []expr.Any{
		&expr.Immediate{Register: 1, Data: binaryutil.BigEndian.PutUint16(f.port)},
		&expr.Redir{RegisterProtoMin: 1, RegisterProtoMax: 1, Flags: unix.NF_NAT_RANGE_PROTO_SPECIFIED},
	}
	rule(redirect, from(workloads.device), tcp, []expr.Any{
		addresses,
		&expr.Lookup{SourceRegister: 1, SetName: pods.Name, SetID: pods.ID},
	}, toListener)
	// The port follows the two addresses in the key, in the register after
	// theirs.
	rule(redirect, from(workloads.device), tcp, []expr.Any{
		addresses,
		&expr.Payload{DestRegister: unix.NFT_REG32_02, Base: expr.PayloadBaseTransportHeader, Offset: tcpDestinationOffset, Len: 2},
		&expr.Lookup{SourceRegister: 1, SetName: storage.Name, SetID: storage.ID},
	}, toListener)
	dropped := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	bridges := append([]containerBridge{workloads}, builds...)
	if f.fleet {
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
	// the container that asks. The storage forward's address is in a
	// container's hosts file before the table redirects it, so a connection
	// to it waits there until its first packet is sent again.
	unreached := conn.AddChain(&nftables.Chain{Name: "unreached", Table: table})
	forward := hostproto.StorageForwardAddress().As4()
	rule(unreached, []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4DestinationOffset, Len: 4},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: forward[:]},
	}, dropped)
	rule(unreached, tcp, refused())
	rule(unreached, dropped)
	// Over IPv4 the host serves a container one thing: the listener that
	// carries its connections to pods and to the platform's storage, to
	// connections the host itself redirected, by this table or the next
	// agent's beside it.
	toServed := serve(conn, table, refused(), tcp, conntrack(expr.CtKeySTATUS, destinationRewritten))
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
	rule(host, guarded, toServed)
	for _, bridge := range builds {
		rule(host, from(bridge.device), toServed)
	}
	// What the host itself sends into a bridge passes this hook and what
	// the bridge forwards between its ports does not. A packet here from a
	// container's address is one the host routed for it, which a container
	// that builds its own frames sends by way of the gateway.
	routed := conn.AddChain(&nftables.Chain{
		Name: "routed", Table: conn.AddTable(&nftables.Table{Family: nftables.TableFamilyBridge, Name: f.name}), Type: nftables.ChainTypeFilter,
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
		return err
	}
	if err := f.queueEgressCount(conn, table, private); err != nil {
		return err
	}
	f.table, f.pods, f.storage, f.containers, f.unreached = table, pods, storage, containers, unreached
	if !slices.Contains(f.families, nftables.TableFamilyIPv6) {
		return nil
	}
	table = conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv6, Name: f.name})
	f.hardware = &nftables.Set{Table: table, Name: "hardware", KeyType: nftables.TypeEtherAddr, ID: hardwareSetID}
	if err := conn.AddSet(f.hardware, nil); err != nil {
		return fmt.Errorf("add the hardware address set: %w", err)
	}
	// Over IPv6 the host serves a container nothing, and the two still find
	// each other's hardware addresses. The kernel routes a reset to a
	// link-local address without the interface it belongs to, so it leaves by
	// the machine's first one and never reaches the container; an ICMPv6
	// answer goes back the way the packet came.
	portUnreachable := []expr.Any{&expr.Reject{Type: unix.NFT_REJECT_ICMP_UNREACH, Code: icmpv6PortUnreachable}}
	toServed = serve(conn, table, portUnreachable, protocol(unix.IPPROTO_ICMPV6), []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 1},
		&expr.Cmp{Op: expr.CmpOpGte, Register: 1, Data: []byte{neighbourSolicitation}},
		&expr.Cmp{Op: expr.CmpOpLte, Register: 1, Data: []byte{neighbourAdvertisement}},
	})
	host = conn.AddChain(&nftables.Chain{
		Name: "host", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookInput, Priority: nftables.ChainPriorityFilter,
	})
	rule(host, from(workloads.device), []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: hardwareSourceOffset, Len: 6},
		&expr.Lookup{SourceRegister: 1, SetName: f.hardware.Name, SetID: f.hardware.ID},
	}, toServed)
	for _, bridge := range builds {
		rule(host, from(bridge.device), toServed)
	}
	return nil
}

// serve adds the chain of what the host takes from a container, and returns
// the jump to it: answers to what the host itself opened, and what passes. A
// flow the container opened is no answer, however long it has been open, and
// a TCP connection it opens is refused.
func serve(conn *nftables.Conn, table *nftables.Table, refusal []expr.Any, passes ...[]expr.Any) []expr.Any {
	served := conn.AddChain(&nftables.Chain{Name: "served", Table: table})
	accepted := []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}}
	addRule(conn, served, conntrack(expr.CtKeySTATE, expr.CtStateBitESTABLISHED), []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeyDIRECTION},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{replyDirection}},
	}, accepted)
	addRule(conn, served, conntrack(expr.CtKeySTATE, expr.CtStateBitRELATED), accepted)
	addRule(conn, served, append(passes, accepted)...)
	addRule(conn, served, protocol(unix.IPPROTO_TCP), refusal)
	addRule(conn, served, []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}})
	return []expr.Any{&expr.Verdict{Kind: expr.VerdictJump, Chain: served.Name}}
}

// A reset is sent where every kernel allows one, after routing.
func refused() []expr.Any { return []expr.Any{&expr.Reject{Type: unix.NFT_REJECT_TCP_RST}} }

func protocol(number byte) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{number}},
	}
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
		for _, family := range bridgeTableFamilies() {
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

// redirect makes the tables redirect exactly pods and storage, and keep
// exactly the containers at these addresses and hardware addresses from the
// host.
func (f *bridgeFilter) redirect(pods map[podPair]struct{}, storage map[storageForward]struct{}, containers map[netip.Addr]struct{}, hardware map[hardwareAddress]struct{}) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	changed, err := replaceElements(conn, f.pods, f.held, pods, podPair.key)
	if err != nil {
		return err
	}
	forwarded, err := replaceElements(conn, f.storage, f.forwarded, storage, storageForward.key)
	if err != nil {
		return err
	}
	kept, err := replaceElements(conn, f.containers, f.kept, containers, netip.Addr.AsSlice)
	if err != nil {
		return err
	}
	framed := false
	if f.hardware != nil {
		if framed, err = replaceElements(conn, f.hardware, f.framed, hardware, hardwareAddress.key); err != nil {
			return err
		}
	}
	if !changed && !forwarded && !kept && !framed {
		return nil
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("update the bridge table's addresses: %w", err)
	}
	f.held, f.forwarded, f.kept, f.framed = pods, storage, containers, hardware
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
// on, so those kept from the host stay kept, and a connection to a pod or to
// the storage forward waits unanswered for the next agent instead of being
// refused.
func (f *bridgeFilter) redirectNothing() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	conn.FlushSet(f.pods)
	conn.FlushSet(f.storage)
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
