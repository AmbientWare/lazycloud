package compute

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

const (
	FleetPreparing           FleetState = "preparing"
	FleetStopping            FleetState = "stopping"
	FleetStopped             FleetState = "stopped"
	FleetHibernateUnverified FleetState = "hibernate_unverified"
	FleetImageSaved          FleetState = "image_saved"
)

type FleetHost struct {
	ID                    HostID
	InstanceType          string
	Region                string
	Zone                  string
	ZoneID                string
	Market                Market
	GPU                   string
	Processor             cpu.Processor
	Usable                FleetCapacity
	State                 FleetState
	Load, Packed          FleetCapacity
	Containers            int
	UsedDisks             int
	Protected             bool
	StartRefused          bool
	Requested             bool
	ReserveMode           *ReserveMode
	HibernationConfigured bool
	Stoppable             bool
	HourlyMicros          *int64
	PhaseAt               time.Time
	Replaces              *HostID
	RightsizeRefusedAt    *time.Time
	StoppedAt             *time.Time
	Slept                 bool
	HandsBack             bool
	Moves                 []Requirement
	Stays                 bool
}

func (h FleetHost) market() ReserveMarket { return reserveMarketOf(h.Market, h.GPU) }

func (h FleetHost) room() FleetCapacity { return h.Usable.Minus(h.Load).Clamp() }

func (h FleetHost) resumable() bool {
	return h.State == FleetStopped || h.State == FleetHibernateUnverified || h.State == FleetImageSaved
}

func (h FleetHost) reserve() bool {
	return h.resumable() || h.State == FleetPreparing || h.State == FleetStopping
}

func (h FleetHost) capacity() HostCapacity {
	free := h.room()
	room := HostCapacity{
		Host: h.ID, Kind: KindPlatform, Provider: ProviderAWS, Region: h.Region, Zone: h.Zone, ZoneID: h.ZoneID,
		Market: h.Market, GPUType: h.GPU, GPUCount: h.Usable.GPUs, Processor: h.Processor,
		CPUMillis: h.Usable.CPUMillis, MemoryBytes: h.Usable.MemoryBytes,
		FreeCPUMillis: free.CPUMillis, FreeMemoryBytes: free.MemoryBytes, FreeGPUs: free.GPUs, HandsBack: h.HandsBack,
		Packed: h.Packed,
	}
	if t, ok := CatalogTypeNamed(h.InstanceType); ok {
		room.FreeDiskSlots = max(0, t.DiskSlots()-h.UsedDisks)
	}
	return room
}

type DemandGroup struct {
	Need       Requirement
	Containers []PendingContainer
}

type PendingContainer struct {
	ID    uuid.UUID
	Since time.Time
	Host  *HostID
}

type FleetSnapshot struct {
	Now                             time.Time
	Hosts                           []FleetHost
	Pending                         []DemandGroup
	Recent, Started, Burst, Arrived map[ReserveMarket]FleetCapacity
	RecentDisks                     map[ReserveMarket]int
	Offers                          OfferInputs
	HostRoom                        int
	ReserveRoom                     int
	BatchWait                       time.Duration
	Holds                           map[ReserveMarket]MarketHolds
	AtLossSpent                     int64
}

type FleetActionKind string

const (
	ActionResume          FleetActionKind = "resume"
	ActionBuy             FleetActionKind = "buy"
	ActionBuyReserve      FleetActionKind = "buy_reserve"
	ActionReturnToReserve FleetActionKind = "return_to_reserve"
	ActionDrain           FleetActionKind = "drain"
	ActionRetireReserve   FleetActionKind = "retire_reserve"
	ActionCancel          FleetActionKind = "cancel"
	ActionRightsize       FleetActionKind = "rightsize"
	ActionHandBack        FleetActionKind = "hand_back"
	ActionLend            FleetActionKind = "lend"
)

type ActionReason string

const (
	ReasonWork        ActionReason = "work"
	ReasonFloor       ActionReason = "floor"
	ReasonLoad        ActionReason = "load"
	ReasonSpotWait    ActionReason = "spot_wait"
	ReasonReserve     ActionReason = "reserve"
	ReasonLargest     ActionReason = "largest"
	ReasonCheaper     ActionReason = "cheaper"
	ReasonIdle        ActionReason = "idle"
	ReasonInterrupted ActionReason = "interrupted"
	ReasonSurplus     ActionReason = "surplus"
	ReasonUnclaimed   ActionReason = "unclaimed"
	ReasonSpotHosts   ActionReason = "spot_hosts"
	ReasonSpotRefuses ActionReason = "spot_refuses"
	ReasonUnneeded    ActionReason = "unneeded"
)

func (r ActionReason) Message() string {
	switch r {
	case ReasonWork:
		return "pending work"
	case ReasonFloor:
		return "the warm floor"
	case ReasonLoad:
		return "headroom for load and arrivals"
	case ReasonSpotWait:
		return "Spot refused past the Spot wait"
	case ReasonReserve:
		return "the stopped target"
	case ReasonLargest:
		return "a reserve that fits the largest shape"
	case ReasonCheaper:
		return "a cheaper type pays back"
	case ReasonIdle:
		return "idle past its timeout"
	case ReasonInterrupted:
		return "stopped after its reclaim notice"
	case ReasonSurplus:
		return "beyond the stopped target"
	case ReasonUnclaimed:
		return "nothing waits for it"
	case ReasonSpotHosts:
		return "Spot can host its work"
	case ReasonUnneeded:
		return "no database runs on it"
	case ReasonSpotRefuses:
	}
	return "Spot cannot host its work"
}

type FleetAction struct {
	Kind       FleetActionKind
	Reason     ActionReason
	Market     ReserveMarket
	Host       *HostID
	Offer      *FleetOffer
	Mode       *ReserveMode
	Containers []uuid.UUID
	Holds      FleetCapacity
}

type ContainerWait struct {
	Container uuid.UUID
	Wait      *CapacityWait
	Host      *HostID
	Action    *int
}

type MarketPlan struct {
	Market                            ReserveMarket
	Load                              FleetCapacity
	WarmTarget, WarmFree, WarmPending FleetCapacity
	StoppedTarget                     FleetCapacity
	ReserveReady, ReservePending      FleetCapacity
	Shortfall, StoppedShortfall       FleetCapacity
	Holds                             MarketHolds
	Reason                            CapacityWait
	States                            []FleetStateCapacity
}

type FleetPlan struct {
	Markets   []MarketPlan
	Actions   []FleetAction
	Waits     []ContainerWait
	BatchWait time.Duration
}

func PlanFleet(p Policy, s FleetSnapshot) FleetPlan {
	ps := &pass{
		p: p, s: s, hosts: slices.Clone(s.Hosts),
		used: map[ReserveMarket]int{}, waiting: map[ReserveMarket]bool{}, limited: map[ReserveMarket]bool{}, batched: map[ReserveMarket]bool{},
		hostRoom: s.HostRoom, reserveRoom: s.ReserveRoom, offers: map[string]ranking{}, byMarket: map[ReserveMarket]*marketView{},
		claimed: map[HostID]bool{}, quotaUsed: QuotaUse(s.Hosts, s.Offers.Catalog), spot: freshSpot(p, s.Offers.Spot, s.Now),
		classReads: map[string]int64{}, spotOffers: map[spotNeed]bool{},
	}
	ps.s.Offers.QuotaUsed = maps.Clone(ps.quotaUsed)
	for _, g := range s.Pending {
		if g.Need.Read != nil {
			_, key := ps.classKey(g.Need)
			ps.classReads[key] = max(ps.classReads[key], g.Need.Read.Bytes)
		}
	}
	ps.handBack()
	items := ps.pendingItems()
	views := ps.targets(items)
	ps.cover(items)
	for _, v := range views {
		ps.keep(v)
		ps.grow(v)
		ps.reserves(v)
		ps.rightsize(v)
		ps.plan.Markets = append(ps.plan.Markets, ps.report(v))
	}
	return ps.plan
}

type pass struct {
	p                         Policy
	s                         FleetSnapshot
	hosts                     []FleetHost
	plan                      FleetPlan
	planned                   []plannedHost
	used                      map[ReserveMarket]int
	waiting, limited, batched map[ReserveMarket]bool
	hostRoom, reserveRoom     int
	offers                    map[string]ranking
	classReads                map[string]int64
	spotOffers                map[spotNeed]bool
	byMarket                  map[ReserveMarket]*marketView
	claimed                   map[HostID]bool
	partsShort                map[ReserveMarket][]FleetCapacity
	quotaUsed                 map[QuotaKey]int64
	spot                      map[spotPool]SpotQuote
}

type plannedHost struct {
	market  ReserveMarket
	offer   FleetOffer
	reserve bool
	holds   FleetCapacity
}

type marketView struct {
	marketTarget
	kept                         []*FleetHost
	capacity, covered            FleetCapacity
	unplaced                     []FleetCapacity
	retired                      map[HostID]bool
	shortfall, stoppedShort      FleetCapacity
	runningReason, stoppedReason CapacityWait
}

func (ps *pass) inMarket(m ReserveMarket, keep func(FleetHost) bool) []*FleetHost {
	var out []*FleetHost
	for i := range ps.hosts {
		if ps.hosts[i].market() == m && keep(ps.hosts[i]) {
			out = append(out, &ps.hosts[i])
		}
	}
	return out
}

func serving(h FleetHost) bool  { return h.State == FleetServing }
func starting(h FleetHost) bool { return h.State == FleetStarting }

func busy(h FleetHost) bool {
	if h.GPU != "" {
		return h.Load.GPUs > 0
	}
	return h.Containers > 0
}

type coverItem struct {
	id     uuid.UUID
	since  time.Time
	need   Requirement
	market ReserveMarket
	bought *HostID
	wait   int
}

func (ps *pass) pendingItems() []coverItem {
	var items []coverItem
	for _, g := range ps.s.Pending {
		m := ps.demandMarket(g.Need)
		for _, c := range g.Containers {
			ps.plan.Waits = append(ps.plan.Waits, ContainerWait{Container: c.ID})
			items = append(items, coverItem{id: c.ID, since: c.Since, need: g.Need, market: m, bought: c.Host, wait: len(ps.plan.Waits) - 1})
		}
	}
	slices.SortStableFunc(items, func(a, b coverItem) int {
		return cmp.Or(boolOrder(a.bought == nil, b.bought == nil), boolOrder(a.need.Preemptible, b.need.Preemptible), size(b.need)-size(a.need))
	})
	return items
}

func marketNeed(m ReserveMarket) Requirement {
	need := Requirement{Preemptible: m.Preemptible}
	if m.GPU != "" {
		need.GPUs = []string{m.GPU}
	}
	return need
}

func shapeNeed(m ReserveMarket, shape FleetCapacity) Requirement {
	return needOf(marketNeed(m), shape)
}

func needOf(class Requirement, shape FleetCapacity) Requirement {
	class.CPUMillis, class.MemoryBytes, class.GPUCount = shape.CPUMillis, shape.MemoryBytes, shape.GPUs
	return class
}

func reservedShape(r Requirement) FleetCapacity {
	return FleetCapacity{CPUMillis: r.CPUMillis, MemoryBytes: r.MemoryBytes, GPUs: r.GPUsNeeded()}
}

func (ps *pass) marketOffers(m ReserveMarket, reserve bool) []FleetOffer {
	return ps.marketRanking(m, reserve).offers
}

func (ps *pass) marketRanking(m ReserveMarket, reserve bool) ranking {
	key := m.String() + "/" + boolKey(reserve)
	if r, ok := ps.offers[key]; ok {
		return r
	}
	need := marketNeed(m)
	need.Read = ps.s.Offers.marketRead(m)
	r := ranking{refs: sizeRefs(ps.p, need, reserve, ps.s.Offers)}
	if r.refs != nil {
		r.soon = RankOffers(ps.p, need, reserve, availableSoon(ps.p, ps.s.Offers))
	}
	r.offers = slices.DeleteFunc(RankOffers(ps.p, need, reserve, ps.s.Offers), func(o FleetOffer) bool {
		return o.Market != m.buyMarket() || o.Type.GPU != m.GPU
	})
	ps.offers[key] = r
	return r
}

type ranking struct{ offers, refs, soon []FleetOffer }

func (ps *pass) retiresForReadRegion(v *marketView, region string) bool {
	read := ps.s.Offers.marketRead(v.m)
	if read == nil || region == read.Region {
		return false
	}
	rebuy, ok := ps.cheapestLargestReserveOffer(v)
	return ok && rebuy.Region == read.Region && rebuyPaysForReads(ps.p, rebuy, read, region)
}

func (ps *pass) cheapestLargestReserveOffer(v *marketView) (FleetOffer, bool) {
	offers := preferHibernating(ps.marketOffers(v.m, true), v.largest, v.largestDisks)
	i := slices.IndexFunc(offers, func(o FleetOffer) bool { return v.fits(o.Usable, o.Type) })
	if i < 0 {
		return FleetOffer{}, false
	}
	return offers[i], true
}

func rebuyPaysForReads(p Policy, rebuy FleetOffer, read *VolumeRead, region string) bool {
	provisioning := rebuy.HourlyMicros * int64(p.Provision/time.Second)
	readsSaved := readMicros(p, read, region) * int64(p.CostHorizon/time.Second)
	return provisioning < readsSaved
}

func boolKey(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (ps *pass) typeNamed(name string) (CatalogType, bool) {
	i := slices.IndexFunc(ps.s.Offers.Catalog, func(t CatalogType) bool { return t.Name == name })
	if i < 0 {
		return CatalogType{}, false
	}
	return ps.s.Offers.Catalog[i], true
}

func (ps *pass) stoppedMicros(h FleetHost) int64 {
	t, ok := ps.typeNamed(h.InstanceType)
	if !ok {
		return 0
	}
	return t.volumesMicros(h.Region, h.ReserveMode != nil && *h.ReserveMode == ReserveHibernate, h.ReserveMode != nil)
}

func (ps *pass) cooled(h FleetHost) bool {
	return cooled(ps.s.Offers.Cooldowns, ps.s.Now, h.Region, h.ZoneID, h.InstanceType, h.Market)
}

func (ps *pass) room(m ReserveMarket) int { return ps.p.MaxGrowthActions - ps.used[m] }

func (ps *pass) batching() bool {
	if ps.s.BatchWait <= 0 {
		return false
	}
	ps.plan.BatchWait = ps.s.BatchWait
	return true
}

func (ps *pass) limits(nodes int, r ranking) CoverLimits {
	return CoverLimits{Nodes: nodes, VCPUs: quotaRoom(ps.s.Offers.Quotas, ps.quotaUsed), Sized: func(o FleetOffer, holds FleetCapacity, disks int) bool {
		return ps.p.sized(o, holds, disks, r.refs, r.soon)
	}}
}

func (ps *pass) quotaOf(region, instanceType string, market Market) (QuotaKey, int64) {
	t, _ := ps.typeNamed(instanceType)
	class, _ := QuotaClassOf(instanceType)
	return QuotaKey{Region: region, Class: class, Market: market}, t.VCPUs()
}

func (ps *pass) startable(h FleetHost) bool {
	key, vcpus := ps.quotaOf(h.Region, h.InstanceType, h.Market)
	left, known := quotaRoom(ps.s.Offers.Quotas, ps.quotaUsed)[key]
	return !known || left >= vcpus
}

func (ps *pass) start(region, instanceType string, market Market) {
	key, vcpus := ps.quotaOf(region, instanceType, market)
	ps.quotaUsed[key] += vcpus
}

func (ps *pass) act(a FleetAction) int {
	switch a.Kind {
	case ActionResume, ActionBuy, ActionBuyReserve, ActionRightsize:
		ps.used[a.Market]++
	case ActionReturnToReserve, ActionDrain, ActionRetireReserve, ActionCancel, ActionHandBack, ActionLend:
	}
	ps.plan.Actions = append(ps.plan.Actions, a)
	return len(ps.plan.Actions) - 1
}

func (ps *pass) buy(m ReserveMarket, o FleetOffer, kind FleetActionKind, reason ActionReason, holds FleetCapacity, containers []uuid.UUID,
	replaces *HostID) int {
	reserve := kind == ActionBuyReserve
	var mode *ReserveMode
	if reserve {
		mode = new(ReserveStop)
		if o.Hibernate {
			mode = new(ReserveHibernate)
		}
		ps.reserveRoom--
	}
	ps.hostRoom--
	ps.planned = append(ps.planned, plannedHost{market: reserveMarketOf(o.Market, o.Type.GPU), offer: o, reserve: reserve, holds: holds})
	ps.start(o.Region, o.Type.Name, o.Market)
	return ps.act(FleetAction{Kind: kind, Reason: reason, Market: m, Host: replaces, Offer: &o, Mode: mode, Containers: containers, Holds: holds})
}

func (ps *pass) resume(m ReserveMarket, h *FleetHost, reason ActionReason, containers []uuid.UUID) {
	if h.State != FleetStopping {
		ps.hostRoom--
		ps.start(h.Region, h.InstanceType, h.Market)
	}
	h.State = FleetStarting
	ps.reserveRoom++
	ps.act(FleetAction{Kind: ActionResume, Reason: reason, Market: m, Host: new(h.ID), Containers: containers})
}

func size(r Requirement) int {
	return r.GPUsNeeded()<<40 + int(r.CPUMillis) + int(r.MemoryBytes>>20)/4
}

type bin struct {
	host *FleetHost
	room HostCapacity
}

func take(bins []bin, rooms []HostCapacity, it coverItem, floor FleetCapacity) int {
	i := ChooseHost(rooms, it.need, floor)
	if i >= 0 {
		bins[i].room.Reserve(it.need)
		rooms[i] = bins[i].room
	}
	return i
}

func binRooms(bins []bin) []HostCapacity {
	rooms := make([]HostCapacity, len(bins))
	for i, b := range bins {
		rooms[i] = b.room
	}
	return rooms
}

func (ps *pass) cover(items []coverItem) {
	var ready, coming []bin
	for i := range ps.hosts {
		h := &ps.hosts[i]
		switch h.State {
		case FleetServing:
			ready = append(ready, bin{host: h, room: h.capacity()})
		case FleetStarting:
			if !ps.stalled(*h) {
				coming = append(coming, bin{host: h, room: h.capacity()})
			}
		case FleetDraining, FleetUnavailable, FleetTerminating, FleetPreparing, FleetStopping, FleetStopped,
			FleetHibernateUnverified, FleetImageSaved:
		}
	}
	readyRooms, comingRooms := binRooms(ready), binRooms(coming)
	floor := ps.p.OnDemand.Warm.Floor
	var left []coverItem
	for _, it := range items {
		if it.need.Machine != "" || it.need.Connection != nil {
			continue
		}
		if i := ps.boughtBin(it, ready, readyRooms); i >= 0 {
			ready[i].room.Reserve(it.need)
			readyRooms[i] = ready[i].room
			ready[i].host.Load = ready[i].host.Load.Plus(reservedShape(it.need))
			ps.claimed[ready[i].host.ID] = true
			ps.plan.Waits[it.wait].Host = it.bought
			continue
		}
		if i := take(ready, readyRooms, it, floor); i >= 0 {
			ready[i].host.Load = ready[i].host.Load.Plus(reservedShape(it.need))
			ps.claimed[ready[i].host.ID] = true
			continue
		}
		if it.bought != nil {
			if i := slices.IndexFunc(coming, func(b bin) bool { return b.host.ID == *it.bought }); i >= 0 {
				coming[i].room.Reserve(it.need)
				comingRooms[i] = coming[i].room
				coming[i].host.Load = coming[i].host.Load.Plus(reservedShape(it.need))
				ps.claimed[coming[i].host.ID] = true
				ps.provisioning(it, new(coming[i].host.ID), nil)
				continue
			}
		}
		booting := it
		booting.need.Packs = false
		if i := ps.comingFor(coming, comingRooms, booting, floor); i >= 0 {
			coming[i].host.Load = coming[i].host.Load.Plus(reservedShape(it.need))
			ps.claimed[coming[i].host.ID] = true
			ps.provisioning(it, new(coming[i].host.ID), nil)
			continue
		}
		left = append(left, it)
	}
	ps.partsShort = map[ReserveMarket][]FleetCapacity{}
	for m, v := range ps.byMarket {
		var rooms []FleetCapacity
		for i, b := range ready {
			if b.host.market() == m {
				rooms = append(rooms, roomOf(readyRooms[i]))
			}
		}
		ps.partsShort[m] = unplaced(rooms, v.wantParts)
	}
	ps.buyFor(ps.resumeFor(left))
}

func roomOf(r HostCapacity) FleetCapacity {
	return FleetCapacity{CPUMillis: r.FreeCPUMillis, MemoryBytes: r.FreeMemoryBytes, GPUs: r.FreeGPUs}
}

func (ps *pass) comingFor(coming []bin, rooms []HostCapacity, it coverItem, floor FleetCapacity) int {
	i := ChooseHost(rooms, it.need, floor)
	if i < 0 {
		return -1
	}
	h := coming[i].host
	if ps.remaining(*h) > ps.resumeTime(it.need) && ps.reserveFits(it) {
		return -1
	}
	coming[i].room.Reserve(it.need)
	rooms[i] = coming[i].room
	return i
}

func (ps *pass) remaining(h FleetHost) time.Duration {
	launch := ps.p.Starts.Launch
	if h.GPU != "" {
		launch = ps.p.Starts.GPULaunch
	}
	return max(0, launch-ps.s.Now.Sub(h.PhaseAt))
}

func (ps *pass) resumeTime(need Requirement) time.Duration {
	if need.GPUsNeeded() > 0 {
		return ps.p.Starts.GPUResume
	}
	return ps.p.Starts.Resume
}

func (ps *pass) reserveFits(it coverItem) bool {
	return slices.ContainsFunc(ps.hosts, func(h FleetHost) bool {
		return h.market() == it.market && ps.ready(h, true) && h.capacity().Fits(it.need) && ps.room(it.market) > 0
	})
}

func (ps *pass) boughtBin(it coverItem, ready []bin, rooms []HostCapacity) int {
	if it.bought == nil {
		return -1
	}
	i := slices.IndexFunc(ready, func(b bin) bool { return b.host.ID == *it.bought })
	if i < 0 || !rooms[i].Fits(it.need) {
		return -1
	}
	return i
}

func (ps *pass) provisioning(it coverItem, host *HostID, action *int) {
	w := &ps.plan.Waits[it.wait]
	w.Wait, w.Host, w.Action = new(WaitProvisioning), host, action
}

func (ps *pass) waits(it coverItem, wait CapacityWait) {
	ps.plan.Waits[it.wait].Wait = new(wait)
	ps.waiting[it.market] = true
}

func (ps *pass) demandMarket(need Requirement) ReserveMarket {
	m := ReserveMarket{Preemptible: need.Preemptible}
	if need.GPUsNeeded() == 0 {
		return m
	}
	m.GPU = GPUAny
	if models := ps.gpuModels(need, ps.classOffers(need).offers); len(models) > 0 {
		m.GPU = models[0]
	} else if i := slices.IndexFunc(need.GPUs, func(model string) bool { return model != GPUAny }); i >= 0 {
		m.GPU = need.GPUs[i]
	}
	return m
}

type spotNeed struct {
	class string
	shape FleetCapacity
	disks int
}

func (ps *pass) spotOffered(need Requirement) bool {
	_, class := ps.classKey(need)
	key := spotNeed{class: class, shape: reservedShape(need), disks: need.Disks}
	if offered, ok := ps.spotOffers[key]; ok {
		return offered
	}
	r := ps.classOffers(need)
	models := ps.gpuModels(need, r.offers)
	offered := slices.ContainsFunc(r.offers, func(o FleetOffer) bool {
		return o.Market == MarketSpot && (key.shape.GPUs == 0 || slices.Contains(models, o.Type.GPU)) && o.Usable.Covers(key.shape) &&
			o.Type.DiskSlots() >= need.Disks && ps.p.sized(o, key.shape, need.Disks, r.refs, r.soon)
	})
	ps.spotOffers[key] = offered
	return offered
}

func (ps *pass) handBack() {
	for i := range ps.hosts {
		h := &ps.hosts[i]
		if h.Market != MarketOnDemand || h.State != FleetServing {
			continue
		}
		offered := !slices.ContainsFunc(h.Moves, func(need Requirement) bool { return !ps.spotOffered(need) })
		back := offered && !h.Stays && (h.HandsBack || len(h.Moves) > 0 && !ps.spotCooling(*h))
		if back == h.HandsBack {
			continue
		}
		h.HandsBack = back
		kind, reason := ActionLend, ReasonSpotRefuses
		if back {
			kind, reason = ActionHandBack, ReasonSpotHosts
		}
		ps.act(FleetAction{Kind: kind, Reason: reason, Market: h.market(), Host: new(h.ID)})
	}
}

func (ps *pass) spotCooling(h FleetHost) bool {
	return slices.ContainsFunc(ps.s.Offers.Cooldowns, func(c OfferCooldown) bool {
		t, ok := ps.typeNamed(c.InstanceType)
		return c.Market == MarketSpot && c.Region == h.Region && c.Until.After(ps.s.Now) && ok && t.GPU == h.GPU
	})
}

func (ps *pass) classKey(need Requirement) (Requirement, string) {
	c := Requirement{Region: need.Region, Zone: need.Zone, Processor: need.Processor, Preemptible: need.Preemptible, GPUs: need.GPUs}
	key := "demand/" + c.Region + "/" + c.Zone + "/" + string(c.Processor) + "/" + boolKey(c.Preemptible) + "/" + strings.Join(c.GPUs, ",")
	if need.Read != nil {
		key += "/" + need.Read.Region
		c.Read = &VolumeRead{Region: need.Read.Region, Bytes: ps.classReads[key]}
	}
	return c, key
}

func (ps *pass) classOffers(need Requirement) ranking {
	c, key := ps.classKey(need)
	if r, ok := ps.offers[key]; ok {
		return r
	}
	r := ranking{offers: RankOffers(ps.p, c, false, ps.s.Offers), refs: sizeRefs(ps.p, c, false, ps.s.Offers)}
	if r.refs != nil {
		r.soon = RankOffers(ps.p, c, false, availableSoon(ps.p, ps.s.Offers))
	}
	ps.offers[key] = r
	return r
}

func (ps *pass) gpuModels(need Requirement, offers []FleetOffer) []string {
	type model struct {
		name    string
		rank    int
		stocked bool
		perCard int64
	}
	var models []model
	for _, o := range offers {
		rank := GPURank(need.GPUs, o.Type.GPU)
		if o.Type.GPU == "" || rank < 0 {
			continue
		}
		if _, reserved := ps.p.GPU[o.Type.GPU]; need.GPUs[rank] == GPUAny && !reserved {
			continue
		}
		per := o.HourlyMicros / int64(o.Type.GPUCount)
		if i := slices.IndexFunc(models, func(m model) bool { return m.name == o.Type.GPU }); i >= 0 {
			models[i].perCard = min(models[i].perCard, per)
			continue
		}
		stocked := slices.ContainsFunc(ps.hosts, func(h FleetHost) bool { return h.GPU == o.Type.GPU && h.State != FleetTerminating })
		models = append(models, model{name: o.Type.GPU, rank: rank, stocked: stocked, perCard: per})
	}
	slices.SortFunc(models, func(a, b model) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), boolOrder(!a.stocked, !b.stocked), cmp.Compare(a.perCard, b.perCard), strings.Compare(a.name, b.name))
	})
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = m.name
	}
	return names
}

func (ps *pass) resumeFor(items []coverItem) []coverItem {
	for len(items) > 0 && ps.hostRoom > 0 {
		h, taken := ps.bestReserve(items)
		if h == nil {
			break
		}
		var ids []uuid.UUID
		for _, n := range taken {
			ids = append(ids, items[n].id)
		}
		ps.resume(items[taken[0]].market, h, ReasonWork, ids)
		var rest []coverItem
		for n, it := range items {
			if slices.Contains(taken, n) {
				ps.provisioning(it, new(h.ID), nil)
				continue
			}
			rest = append(rest, it)
		}
		items = rest
	}
	return items
}

func (ps *pass) bestReserve(items []coverItem) (*FleetHost, []int) {
	var best *FleetHost
	var bestTaken []int
	var bestRead int64
	var bestFloor bool
	spotWork := slices.ContainsFunc(items, func(it coverItem) bool { return it.need.Preemptible })
	for i := range ps.hosts {
		h := &ps.hosts[i]
		if !ps.ready(*h, true) {
			continue
		}
		onDemand := h.Market == MarketOnDemand
		lendsCPU := spotWork && onDemand && h.GPU == "" && ps.lendable(*h)
		lends := func(need Requirement) bool { return !onDemand || (lendsCPU || h.GPU != "") && !ps.spotOffered(need) }
		b := bin{host: h, room: h.capacity()}
		var taken []int
		for n, it := range items {
			if ps.room(it.market) <= 0 || !b.room.Fits(it.need) || it.need.Preemptible && !lends(it.need) {
				continue
			}
			b.room.Reserve(it.need)
			taken = append(taken, n)
		}
		if len(taken) == 0 {
			continue
		}
		var read int64
		for _, n := range taken {
			read += readMicros(ps.p, items[n].need.Read, h.Region)
		}
		short := ps.partsShort[h.market()]
		floor := len(short) > 0 && placesAll([]FleetCapacity{roomOf(b.room)}, short)
		if best == nil || cmp.Or(boolOrder(h.market() != items[taken[0]].market, best.market() != items[bestTaken[0]].market),
			boolOrder(h.State == FleetStopping, best.State == FleetStopping),
			cmp.Compare(len(bestTaken), len(taken)), boolOrder(!floor, !bestFloor), cmp.Compare(read, bestRead),
			boolOrder(len(taken) < len(items), len(bestTaken) < len(items)), shapeOrder(h.Usable, best.Usable), ps.retention(h, best)) < 0 {
			best, bestTaken, bestRead, bestFloor = h, taken, read, floor
		}
	}
	return best, bestTaken
}

func (ps *pass) ready(h FleetHost, work bool) bool {
	stopping := h.State == FleetStopping && h.StoppedAt != nil && !ps.stalled(h)
	if h.Protected || h.StartRefused {
		return false
	}
	if h.resumable() {
		return ps.startable(h)
	}
	if !stopping {
		return false
	}
	st := ps.p.Starts
	launch, serves := st.Launch, st.Resume
	if h.GPU != "" {
		launch, serves = st.GPULaunch, st.GPUResume
	}
	serves += max(0, h.StoppedAt.Add(st.SpotDisable).Sub(ps.s.Now))
	return work && serves < launch
}

func (ps *pass) stalled(h FleetHost) bool {
	return h.StoppedAt != nil && ps.s.Now.Sub(*h.StoppedAt) > ps.p.Starts.SpotDisableMax
}

func (ps *pass) leavesLarge(h FleetHost) bool {
	v := ps.byMarket[h.market()]
	return !ps.fitsLargest(v, h) || ps.holdsLargest(v, h.ID)
}

func (ps *pass) fitsLargest(v *marketView, h FleetHost) bool {
	t, _ := ps.typeNamed(h.InstanceType)
	return v.fits(h.Usable, t)
}

func (v *marketView) fits(usable FleetCapacity, t CatalogType) bool {
	return usable.Covers(v.largest) && t.DiskSlots() >= v.largestDisks
}

func (ps *pass) retention(a, b *FleetHost) int {
	costA, knownA := ps.hostCost(*a)
	costB, knownB := ps.hostCost(*b)
	return cmp.Or(boolOrder(!knownA, !knownB), cmp.Compare(costA, costB), cmp.Compare(a.Usable.CPUMillis, b.Usable.CPUMillis),
		cmp.Compare(a.Usable.MemoryBytes, b.Usable.MemoryBytes), strings.Compare(a.ID.String(), b.ID.String()))
}

func (ps *pass) hostCost(h FleetHost) (int64, bool) {
	t, catalogued := ps.typeNamed(h.InstanceType)
	var o FleetOffer
	if catalogued {
		o.TransferMicros = transferMicros(ps.s.Offers.StorageRegion, h.Region, t)
	}
	o.ReadMicros = readMicros(ps.p, ps.s.Offers.marketRead(h.market()), h.Region)
	compute, priced := t.OnDemandMicros(h.Region)
	if h.Market == MarketSpot {
		q, quoted := ps.spot[spotPool{h.Region, h.ZoneID, h.InstanceType}]
		compute, priced = q.HourlyMicros, quoted
	}
	switch {
	case catalogued && priced:
		o.HourlyMicros = compute + t.volumesMicros(h.Region, h.HibernationConfigured, false) + ratesIn(h.Region).ipv4Hour
	case h.HourlyMicros != nil:
		o.HourlyMicros = *h.HourlyMicros
	default:
		return 0, false
	}
	return servingCost(ps.p)(o), true
}

func (ps *pass) resumePays(h *FleetHost, need CoverNeed) bool {
	m := h.market()
	r := ps.marketRanking(m, false)
	result := Cover(r.offers, need, servingCost(ps.p), ps.limits(min(ps.room(m), ps.hostRoom), r))
	if !result.Complete(need) {
		return true
	}
	var purchase int64
	for _, node := range result.Nodes {
		purchase += servingCost(ps.p)(node.Offer) + node.Offer.HourlyMicros*int64(ps.p.Provision/time.Second)
	}
	cost, known := ps.hostCost(*h)
	return known && cost-ps.stoppedMicros(*h)*int64(ps.p.CostHorizon/time.Second) <= purchase
}

func (ps *pass) lendable(h FleetHost) bool {
	v := ps.byMarket[h.market()]
	ready := totalOf(ps.inMarket(v.m, func(r FleetHost) bool { return r.ID != h.ID && r.resumable() && ps.counted(v)(r) }),
		func(r *FleetHost) FleetCapacity { return r.Usable })
	return ready.Covers(v.holds.Stopped.Load) && ps.leavesLarge(h)
}

type demandClass struct {
	need   Requirement
	key    string
	market ReserveMarket
	groups []itemGroup
}

type itemGroup struct {
	shape FleetCapacity
	disks int
	items []coverItem
}

func coverNeed(c *demandClass, only func(itemGroup) bool) (CoverNeed, []int) {
	var need CoverNeed
	var at []int
	for i, g := range c.groups {
		if len(g.items) == 0 || only != nil && !only(g) {
			continue
		}
		need.Items = append(need.Items, CoverItem{Shape: g.shape, Disks: g.disks, Count: len(g.items)})
		at = append(at, i)
	}
	return need, at
}

func (ps *pass) buyFor(items []coverItem) {
	var classes []*demandClass
	for _, it := range items {
		need, key := ps.classKey(it.need)
		n := slices.IndexFunc(classes, func(c *demandClass) bool { return c.key == key })
		if n < 0 {
			classes = append(classes, &demandClass{need: need, key: key, market: it.market})
			n = len(classes) - 1
		}
		c := classes[n]
		shape := reservedShape(it.need)
		i := slices.IndexFunc(c.groups, func(g itemGroup) bool { return g.shape == shape && g.disks == it.need.Disks })
		if i < 0 {
			c.groups = append(c.groups, itemGroup{shape: shape, disks: it.need.Disks})
			i = len(c.groups) - 1
		}
		c.groups[i].items = append(c.groups[i].items, it)
	}
	for _, c := range classes {
		held := ps.hostRoom > 0 && ps.batching()
		if ps.hostRoom > 0 && !held {
			ps.buyClass(c, ps.classOffers(c.need))
		}
		for _, g := range c.groups {
			var short *CapacityWait
			for _, it := range g.items {
				switch {
				case ps.hostRoom <= 0:
					ps.waits(it, WaitLimit)
					ps.limited[c.market] = true
				case held:
					ps.waits(it, WaitBatch)
					ps.batched[c.market] = true
				default:
					if short == nil {
						short = new(ps.shortReason(c.market, needOf(c.need, g.shape), false))
					}
					ps.waits(it, *short)
				}
			}
		}
	}
}

func (ps *pass) buyClass(c *demandClass, r ranking) {
	m, offers := c.market, r.offers
	if m.GPU != "" {
		models := ps.gpuModels(c.need, offers)
		buy := func(market Market, only func(itemGroup) bool) {
			for _, model := range models {
				ps.coverClass(c, ReserveMarket{Preemptible: m.Preemptible, GPU: model}, slices.DeleteFunc(slices.Clone(offers), func(o FleetOffer) bool {
					return o.Type.GPU != model || o.Market != market
				}), r, only, false)
			}
		}
		if !m.Preemptible {
			buy(MarketOnDemand, nil)
			return
		}
		buy(MarketSpot, nil)
		buy(MarketOnDemand, func(g itemGroup) bool { return !ps.spotOffered(g.items[0].need) })
		ps.buyAtLoss(c)
		return
	}
	if v := ps.byMarket[m]; v != nil && m.spotCPU() {
		least := v.headroom.Lower(ps.p.LargestShape.Cap)
		ps.coverClass(c, m, slices.DeleteFunc(slices.Clone(offers), func(o FleetOffer) bool {
			return o.Market != MarketSpot || !o.Usable.Covers(least)
		}), r, nil, false)
	}
	ps.coverClass(c, m, offers, r, nil, false)
}

func (ps *pass) buyAtLoss(c *demandClass) {
	waited := func(it coverItem) bool { return ps.s.Now.Sub(it.since) >= ps.p.SpotWait && !ps.spotOffered(it.need) }
	if !slices.ContainsFunc(c.groups, func(g itemGroup) bool { return slices.ContainsFunc(g.items, waited) }) {
		return
	}
	in := ps.s.Offers
	if !in.OwnerPays && ps.s.AtLossSpent*ps.p.LossCapPercent/100 >= ps.p.LossBudget {
		return
	}
	in.WaiveMargin = true
	r := ranking{offers: RankOffers(ps.p, c.need, false, in), refs: sizeRefs(ps.p, c.need, false, in)}
	r.soon = RankOffers(ps.p, c.need, false, availableSoon(ps.p, in))
	rates := indexRates(in.Rates)
	overCap := func(it coverItem, o FleetOffer) bool {
		if in.OwnerPays {
			return false
		}
		rate, ok := rates[billing.RateClassFor(it.need.Region != "" || it.need.Zone != "", true)][billing.GPUType(o.Type.GPU)]
		return !ok || hourRevenue(rate, reservedShape(it.need))*100 < o.HourlyMicros*(100-ps.p.LossCapPercent)*1000
	}
	for i := range c.groups {
		g := &c.groups[i]
		for _, it := range slices.Clone(g.items) {
			if !waited(it) {
				continue
			}
			alone := &demandClass{need: c.need, key: c.key, market: c.market, groups: []itemGroup{{shape: g.shape, disks: g.disks, items: []coverItem{it}}}}
			for _, market := range []Market{MarketSpot, MarketOnDemand} {
				for _, model := range ps.gpuModels(c.need, r.offers) {
					ps.coverClass(alone, ReserveMarket{Preemptible: true, GPU: model}, slices.DeleteFunc(slices.Clone(r.offers), func(o FleetOffer) bool {
						return o.Type.GPU != model || o.Market != market || overCap(it, o)
					}), r, nil, true)
				}
			}
			if len(alone.groups[0].items) == 0 {
				g.items = slices.DeleteFunc(g.items, func(o coverItem) bool { return o.id == it.id })
			}
		}
	}
}

func (ps *pass) coverClass(c *demandClass, m ReserveMarket, offers []FleetOffer, r ranking, only func(itemGroup) bool, atLoss bool) {
	need, at := coverNeed(c, only)
	if len(at) == 0 {
		return
	}
	result := Cover(offers, need, servingCost(ps.p), ps.limits(min(ps.room(m), ps.hostRoom), r))
	for _, node := range result.Nodes {
		var taken []coverItem
		for i, n := range node.Placed {
			g := &c.groups[at[i]]
			taken = append(taken, g.items[:n]...)
			g.items = g.items[n:]
		}
		ids := make([]uuid.UUID, len(taken))
		var holds FleetCapacity
		for n, it := range taken {
			holds = holds.Plus(reservedShape(it.need))
			ids[n] = it.id
		}
		reason := ReasonWork
		if atLoss {
			reason = ReasonSpotWait
		}
		action := ps.buy(m, node.Offer, ActionBuy, reason, holds, ids, nil)
		for _, it := range taken {
			ps.provisioning(it, nil, new(action))
		}
	}
}

func (ps *pass) shortReason(m ReserveMarket, need Requirement, reserve bool) CapacityWait {
	switch {
	case ps.hostRoom <= 0 || reserve && ps.reserveRoom <= 0:
		return WaitLimit
	case ps.s.BatchWait > 0:
		return WaitBatch
	case ps.room(m) <= 0:
		return WaitDeferred
	}
	offered := func(relax func(*OfferInputs)) bool {
		in := ps.s.Offers
		relax(&in)
		return slices.ContainsFunc(RankOffers(ps.p, need, reserve, in), func(o FleetOffer) bool {
			return o.Market == m.buyMarket() && o.Type.GPU == m.GPU
		})
	}
	switch {
	case offered(func(*OfferInputs) {}):
		return WaitQuota
	case offered(func(in *OfferInputs) { in.Cooldowns = nil }):
		return WaitCooldown
	case offered(func(in *OfferInputs) { in.Quotas = nil }):
		return WaitQuota
	case offered(func(in *OfferInputs) { in.OwnerPays = true }):
		return WaitMargin
	case ps.onlyOtherProcessors(need, reserve):
		return WaitProcessor
	}
	return WaitNoOffer
}

func (ps *pass) onlyOtherProcessors(need Requirement, reserve bool) bool {
	in := ps.s.Offers
	in.Cooldowns, in.Quotas, in.OwnerPays = nil, nil, true
	sold := func(need Requirement) bool { return len(RankOffers(ps.p, need, reserve, in)) > 0 }
	elsewhere := need
	elsewhere.Processor = ""
	return need.Processor != "" && !sold(need) && sold(elsewhere)
}

func (ps *pass) warmFree(v *marketView) FleetCapacity {
	return totalOf(ps.inMarket(v.m, serving), func(h *FleetHost) FleetCapacity { return h.room() })
}

func (ps *pass) warmPending(v *marketView) FleetCapacity {
	pending := totalOf(ps.inMarket(v.m, starting), func(h *FleetHost) FleetCapacity { return h.Usable })
	for _, n := range ps.planned {
		if n.market == v.m && !n.reserve {
			pending = pending.Plus(n.offer.Usable)
		}
	}
	return pending
}

func (ps *pass) report(v *marketView) MarketPlan {
	var reserve, ready FleetCapacity
	for _, h := range ps.inMarket(v.m, FleetHost.reserve) {
		if v.retired[h.ID] {
			continue
		}
		reserve = reserve.Plus(h.Usable)
		if h.resumable() {
			ready = ready.Plus(h.Usable)
		}
	}
	plan := MarketPlan{
		Market: v.m, Load: v.load, WarmTarget: v.headroom, WarmFree: ps.warmFree(v), WarmPending: ps.warmPending(v),
		StoppedTarget: v.holds.Stopped.Load, ReserveReady: ready, ReservePending: reserve.Minus(ready).Clamp(),
		Shortfall: v.shortfall, StoppedShortfall: v.stoppedShort, Holds: v.holds, States: ps.states(v.m),
	}
	switch {
	case ps.limited[v.m]:
		plan.Reason = WaitLimit
	case ps.batched[v.m]:
		plan.Reason = WaitBatch
	case !plan.Shortfall.Empty():
		plan.Reason = v.runningReason
	case !plan.StoppedShortfall.Empty():
		plan.Reason = v.stoppedReason
	}
	return plan
}

func (ps *pass) states(m ReserveMarket) []FleetStateCapacity {
	var out []FleetStateCapacity
	for _, h := range ps.s.Hosts {
		if h.market() != m {
			continue
		}
		i := slices.IndexFunc(out, func(s FleetStateCapacity) bool { return s.State == h.State })
		if i < 0 {
			out = append(out, FleetStateCapacity{State: h.State})
			i = len(out) - 1
		}
		out[i].Machines++
		out[i].Capacity = out[i].Capacity.Plus(h.Usable)
		out[i].Allocated = out[i].Allocated.Plus(h.Load)
	}
	slices.SortFunc(out, func(a, b FleetStateCapacity) int { return strings.Compare(string(a.State), string(b.State)) })
	return out
}
