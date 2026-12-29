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

	staleTableRounds = 8
	bridgeTableWatch = time.Second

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

type podPair struct{ container, pod netip.Addr }

func (p podPair) key() []byte {
	container, pod := p.container.As4(), p.pod.As4()
	return append(container[:], pod[:]...)
}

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
	host      string
	families  []nftables.TableFamily
	workloads containerBridge
	builds    []containerBridge
	port      uint16
	fleet     bool

	table      *nftables.Table
	pods       *nftables.Set
	storage    *nftables.Set
	containers *nftables.Set
	hardware   *nftables.Set
	held       bridgeElements
	redirected *nftables.Chain
	unreached  *nftables.Chain
	egress     egressCounters
}

type bridgeElements struct {
	pods       map[podPair]struct{}
	storage    map[storageForward]struct{}
	containers map[netip.Addr]struct{}
	// Over IPv6 a container also sends from a link-local address Docker does
	// not report, so it is known there by its interface's hardware address.
	hardware map[hardwareAddress]struct{}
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
	return &bridgeFilter{
		name: name, families: bridgeTableFamilies(), workloads: workloads, builds: builds, port: port, fleet: fleet,
		table: &nftables.Table{Family: nftables.TableFamilyIPv4, Name: name},
	}
}

func installBridgeFilter(host string, workloads containerBridge, builds []containerBridge, port uint16, fleet bool) (*bridgeFilter, error) {
	started, ok := processStart(os.Getpid())
	if !ok {
		return nil, errors.New("read this process's start time")
	}
	name := fmt.Sprintf("%s%d-%d-%s-%s", hostproto.BridgeTablePrefix, os.Getpid(), started, uuid.NewString()[:8], host)
	f := newBridgeFilter(name, workloads, builds, port, fleet)
	f.host = host
	return f, f.install()
}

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

// install replaces the table in one batch, its addresses included, so a
// container is held to the bridge throughout.
func (f *bridgeFilter) install() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	if err := f.queue(conn); err != nil {
		return err
	}
	if _, err := f.queueElements(conn, bridgeElements{}, f.held); err != nil {
		return err
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("install the bridge table: %w", err)
	}
	f.egress.mu.Lock()
	f.egress.counting = map[string]egressCounter{}
	f.egress.mu.Unlock()
	return nil
}

func (f *bridgeFilter) redirectTo(port uint16) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	conn.FlushChain(f.redirected)
	f.queueRedirects(conn, port)
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("redirect containers' connections to port %d: %w", port, err)
	}
	f.port = port
	return nil
}

func (f *bridgeFilter) queueRedirects(conn *nftables.Conn, port uint16) {
	from, tcp := inputDevice(expr.CmpOpEq, f.workloads.device), protocol(unix.IPPROTO_TCP)
	// The source and destination addresses lie side by side in the header
	// and are read as one key.
	addresses := &expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4SourceOffset, Len: 8}
	toListener := []expr.Any{
		&expr.Immediate{Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
		&expr.Redir{RegisterProtoMin: 1, RegisterProtoMax: 1, Flags: unix.NF_NAT_RANGE_PROTO_SPECIFIED},
	}
	addRule(conn, f.redirected, from, tcp, []expr.Any{
		addresses,
		&expr.Lookup{SourceRegister: 1, SetName: f.pods.Name, SetID: f.pods.ID},
	}, toListener)
	// The port follows the two addresses in the key, in the register after
	// theirs.
	addRule(conn, f.redirected, from, tcp, []expr.Any{
		addresses,
		&expr.Payload{DestRegister: unix.NFT_REG32_02, Base: expr.PayloadBaseTransportHeader, Offset: tcpDestinationOffset, Len: 2},
		&expr.Lookup{SourceRegister: 1, SetName: f.storage.Name, SetID: f.storage.ID},
	}, toListener)
}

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
	table := conn.AddTable(f.table)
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
	f.pods, f.storage, f.containers = pods, storage, containers
	f.redirected = conn.AddChain(&nftables.Chain{
		Name: "redirect", Table: table, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest,
	})
	f.queueRedirects(conn, f.port)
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
	unreached := conn.AddChain(&nftables.Chain{Name: "unreached", Table: table})
	forward := hostproto.StorageForwardAddress().As4()
	rule(unreached, []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4DestinationOffset, Len: 4},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: forward[:]},
	}, dropped)
	rule(unreached, tcp, refused())
	rule(unreached, dropped)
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
	// The machine's metadata service answers whoever reaches it as the
	// machine itself.
	toMetadata := in(ipv4DestinationOffset, netip.MustParsePrefix(instanceMetadata+"/32"))
	for _, bridge := range bridges {
		rule(host, from(bridge.device), toPods, toUnreached)
		rule(forwarded, from(bridge.device), toPods, toUnreached)
		rule(forwarded, from(bridge.device), toMetadata, toUnreached)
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
	f.unreached = unreached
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

func (f *bridgeFilter) removeStaleTables() error {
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
				if f.stale(other.Name) {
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

func (f *bridgeFilter) redirect(now bridgeElements) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	changed, err := f.queueElements(conn, f.held, now)
	if err != nil || !changed {
		return err
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("update the bridge table's addresses: %w", err)
	}
	f.held = now
	return nil
}

func (f *bridgeFilter) queueElements(conn *nftables.Conn, before, now bridgeElements) (bool, error) {
	pods, err := replaceElements(conn, f.pods, before.pods, now.pods, podPair.key)
	if err != nil {
		return false, err
	}
	storage, err := replaceElements(conn, f.storage, before.storage, now.storage, storageForward.key)
	if err != nil {
		return false, err
	}
	containers, err := replaceElements(conn, f.containers, before.containers, now.containers, netip.Addr.AsSlice)
	if err != nil {
		return false, err
	}
	hardware := false
	if f.hardware != nil {
		if hardware, err = replaceElements(conn, f.hardware, before.hardware, now.hardware, hardwareAddress.key); err != nil {
			return false, err
		}
	}
	return pods || storage || containers || hardware, nil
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

func (f *bridgeFilter) leave(keepingContainers bool) error {
	if keepingContainers {
		return f.holdWhileAway()
	}
	return f.remove()
}

func (f *bridgeFilter) holdWhileAway() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netfilter: %w", err)
	}
	conn.FlushChain(f.unreached)
	addRule(conn, f.unreached, []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}})
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("hold what the bridge table does not redirect: %w", err)
	}
	return nil
}

func (f *bridgeFilter) stale(name string) bool {
	owner, ok := strings.CutPrefix(name, hostproto.BridgeTablePrefix)
	if !ok || name == f.name {
		return false
	}
	parts := strings.SplitN(owner, "-", 4)
	if len(parts) != 4 {
		return true
	}
	pid, started, host := parts[0], parts[1], parts[3]
	return host == f.host || !processRuns(pid, started)
}

func processRuns(pid, started string) bool {
	id, err := strconv.Atoi(pid)
	if err != nil {
		return false
	}
	at, ok := processStart(id)
	return ok && strconv.FormatUint(at, 10) == started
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
