package compute

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// poolIdle is how long an empty pool host stays before it drains.
const poolIdle = 5 * time.Minute

type poolLimits struct {
	maxHosts     int
	placeWithin  time.Duration
	blockVolumes bool
	ioRatio      int64
}

type databaseDemand struct {
	connection *uuid.UUID
	container  uuid.UUID
	size       string
	since      time.Time
	region     string
	at         databasePlace
	bought     *uuid.UUID
}

type databasePlace struct {
	region, zone, avoidZone string
}

func (at databasePlace) admits(region, zone, zoneID string) bool {
	return (at.region == "" || at.region == region) && (at.zone == "" || at.zone == zone || at.zone == zoneID) &&
		(at.avoidZone == "" || (at.avoidZone != zone && at.avoidZone != zoneID))
}

// poolRoom is what a pool host has left for database containers.
type poolRoom struct {
	cpu    cpu.Millis
	memory int64
	slots  int
	io     IOLimit
}

func (r poolRoom) fits(s DatabaseSize) bool {
	return r.cpu >= s.CPUMillis && r.memory >= s.MemoryBytes && r.slots >= 1 && r.io.Covers(s.IO)
}

func (r poolRoom) less(s DatabaseSize) poolRoom {
	return poolRoom{
		cpu: r.cpu - s.CPUMillis, memory: r.memory - s.MemoryBytes, slots: r.slots - 1,
		io: IOLimit{IOPS: r.io.IOPS - s.IO.IOPS, BytesPerSecond: r.io.BytesPerSecond - s.IO.BytesPerSecond},
	}
}

// poolRoomOf is the whole room of a pool host of t offering usable.
func poolRoomOf(t CatalogType, usable FleetCapacity, ioRatio int64) poolRoom {
	return poolRoom{cpu: usable.CPUMillis, memory: usable.MemoryBytes, slots: t.BlockVolumeSlots(), io: t.IOBudget(ioRatio)}
}

type poolHost struct {
	id                   uuid.UUID
	region, zone, zoneID string
	phase                Phase
	serving              bool
	containers           int
	idleSince            time.Time
	size, free           poolRoom
}

// fullness ranks hosts for packing: the share of CPU and memory left free
// after placing s, lowest first.
func (h poolHost) fullness(s DatabaseSize) float64 {
	after := h.free.less(s)
	return float64(after.cpu)/float64(max(h.size.cpu, 1)) + float64(after.memory)/float64(max(h.size.memory, 1))
}

type poolBuy struct {
	host  uuid.UUID
	offer FleetOffer
}

type poolPlan struct {
	buys                      []poolBuy
	drains, cancels, unplaced []uuid.UUID
	waits                     []ContainerWait
}

// planPool packs pending database containers onto pool hosts: each keeps
// the host it was given while that host still takes it, then goes to the
// fullest host in its zone that fits it by CPU, memory, volume slots and
// IO budget, and otherwise to a new host of the smallest pool type that
// fits it, which later containers pack onto too. A ready host whose
// container was not placed on it within placeWithin ends; an empty host
// drains after poolIdle, and one not yet launched is cancelled.
func planPool(p Policy, now time.Time, hosts []poolHost, pending []databaseDemand, in OfferInputs, limits poolLimits) (poolPlan, error) {
	var plan poolPlan
	pending = slices.Clone(pending)
	slices.SortStableFunc(pending, func(a, b databaseDemand) int { return a.since.Compare(b.since) })
	hosts = slices.Clone(hosts)
	byID := map[uuid.UUID]int{}
	for i, h := range hosts {
		byID[h.id] = i
	}
	leaving := map[uuid.UUID]bool{}
	for _, d := range pending {
		i, given := byID[pick.Value(d.bought)]
		if !given {
			continue
		}
		h := hosts[i]
		if h.serving && h.containers == 0 && !leaving[h.id] && now.Sub(pick.Later(h.idleSince, d.since)) >= limits.placeWithin {
			plan.unplaced, leaving[h.id] = append(plan.unplaced, h.id), true
		}
	}
	placed := map[uuid.UUID]int{}
	waits := make([]ContainerWait, len(pending))
	settled := make([]bool, len(pending))
	place := func(n, i int, size DatabaseSize) {
		hosts[i].free = hosts[i].free.less(size)
		placed[hosts[i].id]++
		waits[n] = ContainerWait{Container: pending[n].container, Host: new(HostID(hosts[i].id))}
		if !hosts[i].serving {
			waits[n].Wait = new(WaitProvisioning)
		}
		settled[n] = true
	}
	takes := func(h poolHost, d databaseDemand, size DatabaseSize) bool {
		return !leaving[h.id] && d.at.admits(h.region, h.zone, h.zoneID) && h.free.fits(size)
	}
	for n, d := range pending {
		size, sold := DatabaseSizeNamed(d.size)
		if i, given := byID[pick.Value(d.bought)]; sold && given && takes(hosts[i], d, size) {
			place(n, i, size)
		}
	}
	in.QuotaUsed = maps.Clone(in.QuotaUsed)
	if in.QuotaUsed == nil {
		in.QuotaUsed = map[QuotaKey]int64{}
	}
	in.Catalog, in.OwnerPays = Catalog(true), true
	live := len(hosts) - len(leaving)
	for n, d := range pending {
		if settled[n] {
			continue
		}
		waits[n] = ContainerWait{Container: d.container}
		size, sold := DatabaseSizeNamed(d.size)
		if !sold {
			waits[n].Wait = new(WaitNoOffer)
			continue
		}
		best := -1
		for i, h := range hosts {
			if takes(h, d, size) && (best < 0 || cmp.Or(cmp.Compare(h.fullness(size), hosts[best].fullness(size)),
				cmp.Compare(h.id.String(), hosts[best].id.String())) < 0) {
				best = i
			}
		}
		switch {
		case best >= 0:
			place(n, best, size)
			continue
		case !limits.blockVolumes:
			waits[n].Wait = new(WaitNoOffer)
			continue
		case live+len(plan.buys) >= limits.maxHosts:
			waits[n].Wait = new(WaitLimit)
			continue
		}
		offer, wait := poolOffer(p, d, size, in, limits.ioRatio)
		if wait != WaitNone {
			waits[n].Wait = new(wait)
			continue
		}
		id, err := uuid.NewV7()
		if err != nil {
			return poolPlan{}, fmt.Errorf("name a host: %w", err)
		}
		in.QuotaUsed[offer.Quota] += offer.Type.VCPUs()
		plan.buys = append(plan.buys, poolBuy{host: id, offer: offer})
		room := poolRoomOf(offer.Type, offer.Usable, limits.ioRatio)
		hosts = append(hosts, poolHost{
			id: id, region: offer.Region, zone: offer.Zone, zoneID: offer.ZoneID, phase: PhaseRequested, size: room, free: room,
		})
		byID[id] = len(hosts) - 1
		place(n, len(hosts)-1, size)
	}
	plan.waits = waits
	for _, h := range hosts[:len(hosts)-len(plan.buys)] {
		switch {
		case leaving[h.id] || h.containers > 0 || placed[h.id] > 0:
		case h.phase == PhaseRequested:
			plan.cancels = append(plan.cancels, h.id)
		case h.phase == PhaseReady && now.Sub(h.idleSince) >= poolIdle:
			plan.drains = append(plan.drains, h.id)
		}
	}
	return plan, nil
}

// poolOffer is the smallest pool type that takes a container of size, in
// a zone d admits, cheapest first among types of that size.
func poolOffer(p Policy, d databaseDemand, size DatabaseSize, in OfferInputs, ioRatio int64) (FleetOffer, CapacityWait) {
	if d.at.region != "" {
		network, served := in.Networks[d.at.region]
		if !served {
			return FleetOffer{}, WaitNoOffer
		}
		in.Networks = map[string]Network{d.at.region: network}
	}
	need := Requirement{Region: d.region, Zone: d.at.zone, CPUMillis: size.CPUMillis, MemoryBytes: size.MemoryBytes, Database: true}
	ranked := func(in OfferInputs) []FleetOffer {
		offers := slices.DeleteFunc(RankOffers(p, need, false, in), func(o FleetOffer) bool {
			return !d.at.admits(o.Region, o.Zone, o.ZoneID) || !poolRoomOf(o.Type, o.Usable, ioRatio).fits(size)
		})
		slices.SortStableFunc(offers, func(a, b FleetOffer) int { return cmp.Compare(a.Type.VCPUs(), b.Type.VCPUs()) })
		return offers
	}
	if offers := ranked(in); len(offers) > 0 {
		return offers[0], WaitNone
	}
	offered := func(relax func(*OfferInputs)) bool {
		relaxed := in
		relax(&relaxed)
		return len(ranked(relaxed)) > 0
	}
	switch {
	case offered(func(in *OfferInputs) { in.Cooldowns = nil }):
		return FleetOffer{}, WaitCooldown
	case offered(func(in *OfferInputs) { in.Quotas = nil }):
		return FleetOffer{}, WaitQuota
	}
	return FleetOffer{}, WaitNoOffer
}

func (ps *fleetPass) pool(a account, rows []PlannerHostsRow, pending []databaseDemand, in OfferInputs, others []FleetHost) (map[QuotaKey]int64, error) {
	held := make([]FleetHost, 0, len(rows))
	var hosts []poolHost
	for _, row := range rows {
		h := fleetHostOf(row, ps.r.now)
		held = append(held, h)
		if !slices.Contains([]Phase{PhaseRequested, PhaseProvisioning, PhaseBooting, PhaseJoining, PhaseReady}, Phase(row.Phase)) {
			continue
		}
		t, _ := CatalogTypeNamed(row.InstanceType)
		size := poolRoomOf(t, h.Usable, ps.c.fleet.DatabaseIOOversubscription)
		free := size
		free.cpu, free.memory = size.cpu-h.Load.CPUMillis, size.memory-h.Load.MemoryBytes
		for _, name := range row.DatabaseSizes {
			s, _ := DatabaseSizeNamed(name)
			free.slots--
			free.io = IOLimit{IOPS: free.io.IOPS - s.IO.IOPS, BytesPerSecond: free.io.BytesPerSecond - s.IO.BytesPerSecond}
		}
		hosts = append(hosts, poolHost{
			id: row.ID, region: row.Region, zone: row.AvailabilityZone, zoneID: row.AvailabilityZoneID,
			phase: Phase(row.Phase), serving: h.State == FleetServing, containers: int(row.Containers),
			idleSince: pick.Later(row.PhaseAt, ps.r.poolStopped[row.ID]), size: size, free: free,
		})
	}
	used := QuotaUse(held, FleetCatalog())
	in.QuotaUsed = QuotaUse(slices.Concat(others, held), FleetCatalog())
	plan, err := planPool(ps.p, ps.r.now, hosts, pending, in, poolLimits{
		maxHosts: ps.c.fleet.MaxDatabaseHosts, placeWithin: ps.c.fleet.DatabasePlaceTimeout, blockVolumes: a.blockVolumes,
		ioRatio: ps.c.fleet.DatabaseIOOversubscription,
	})
	if err != nil {
		return nil, err
	}
	for _, b := range plan.buys {
		h := requested(b.host, a, b.offer, FleetAction{Kind: ActionBuy, Reason: ReasonWork})
		h.DatabasePool = true
		ps.w.buys, ps.reasons[b.host] = append(ps.w.buys, h), ReasonWork
		used[b.offer.Quota] += b.offer.Type.VCPUs()
	}
	for _, id := range plan.cancels {
		ps.w.retires, ps.reasons[id] = append(ps.w.retires, id), ReasonUnclaimed
	}
	ps.w.unneeded = append(ps.w.unneeded, plan.drains...)
	ps.w.unplaced = append(ps.w.unplaced, plan.unplaced...)
	ps.settleWaits(FleetPlan{Waits: plan.waits}, nil)
	return used, nil
}

func quotasLess(quotas []VCPUQuota, used map[QuotaKey]int64) []VCPUQuota {
	out := slices.Clone(quotas)
	for i := range out {
		out[i].VCPUs -= used[out[i].Key]
	}
	return out
}
