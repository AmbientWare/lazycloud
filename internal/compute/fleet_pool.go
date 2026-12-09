package compute

import (
	"cmp"
	"context"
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

const (
	launchBackoff    = time.Minute
	launchBackoffMax = 30 * time.Minute
	launchMemory     = 6 * time.Hour
)

// poolKey is what a pool host is bought as.
type poolKey struct {
	instanceType, region, zone string
}

// poolFailures are the recent pool hosts of one key that failed before
// running a container; the latest is host.
type poolFailures struct {
	count   int
	last    time.Time
	host    uuid.UUID
	failure Failure
	message string
}

func (f poolFailures) retryAt() time.Time {
	if f.count == 0 {
		return time.Time{}
	}
	return f.last.Add(min(launchBackoffMax, launchBackoff<<min(f.count-1, 16)))
}

func readPoolFailures(ctx context.Context, q *Queries) (map[poolKey]poolFailures, error) {
	rows, err := q.PoolLaunchFailures(ctx, launchMemory.Seconds())
	if err != nil {
		return nil, fmt.Errorf("read failed database pool launches: %w", err)
	}
	out := make(map[poolKey]poolFailures, len(rows))
	for _, r := range rows {
		out[poolKey{r.InstanceType, r.Region, r.AvailabilityZone}] = poolFailures{
			count: int(r.Failures), last: r.FailedAt, host: r.HostID, failure: Failure(r.Failure), message: r.Message,
		}
	}
	return out, nil
}

// DatabaseHostFailure is why the pool host a database's start waited for
// failed before it ran anything, and when the planner buys another.
type DatabaseHostFailure struct {
	Failure  Failure
	Message  string
	FailedAt time.Time
	RetryAt  time.Time
}

// DatabaseHostFailures reads, by database, the failed launch each
// database's start waits out; a database not waiting on one is absent.
func DatabaseHostFailures(ctx context.Context, db DBTX, databases []uuid.UUID) (map[uuid.UUID]DatabaseHostFailure, error) {
	out := map[uuid.UUID]DatabaseHostFailure{}
	if len(databases) == 0 {
		return out, nil
	}
	q := New(db)
	cooling, err := q.DatabasesCoolingHosts(ctx, databases)
	if err != nil || len(cooling) == 0 {
		return out, err
	}
	failures, err := readPoolFailures(ctx, q)
	if err != nil {
		return nil, err
	}
	for _, c := range cooling {
		if f, failed := failures[poolKey{c.InstanceType, c.Region, c.AvailabilityZone}]; failed {
			out[c.DatabaseID] = DatabaseHostFailure{Failure: f.failure, Message: f.message, FailedAt: f.last, RetryAt: f.retryAt()}
		}
	}
	return out, nil
}

type poolLimits struct {
	maxHosts     int
	placeWithin  time.Duration
	blockVolumes bool
	failures     map[poolKey]poolFailures
}

type databaseDemand struct {
	connection *uuid.UUID
	container  uuid.UUID
	size       string
	since      time.Time
	region     string
	at         databasePlace
	// bought is the host the planner packed the container onto, and ranOn
	// the host its database's previous container ran on.
	bought, ranOn *uuid.UUID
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
}

func (r poolRoom) fits(s DatabaseSize) bool {
	return r.cpu >= s.CPUMillis && r.memory >= s.MemoryBytes && r.slots >= 1
}

func (r poolRoom) less(s DatabaseSize) poolRoom {
	return poolRoom{cpu: r.cpu - s.CPUMillis, memory: r.memory - s.MemoryBytes, slots: r.slots - 1}
}

// poolRoomOf is the whole room of a pool host of t offering usable.
func poolRoomOf(t CatalogType, usable FleetCapacity) poolRoom {
	return poolRoom{cpu: usable.CPUMillis, memory: usable.MemoryBytes, slots: t.BlockVolumeSlots()}
}

type poolHost struct {
	id                   uuid.UUID
	region, zone, zoneID string
	phase                Phase
	serving              bool
	// legacy hosts are of a type the pool no longer buys; they take back
	// only the databases that ran on them.
	legacy bool
	// containers run on the host; held are packed onto it and pending
	// outside the demand planned.
	containers, held int
	idleSince        time.Time
	size, free       poolRoom
}

// open is whether new containers may be packed onto the host: one that
// booted must be serving.
func (h poolHost) open() bool { return h.phase != PhaseReady || h.serving }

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
// the host it was given while that host still takes it, then goes back to
// the host its database last ran on, then to the fullest serving or coming
// host in its zone that fits it by CPU, memory and volume slots, and
// otherwise to a new host of the smallest pool type that fits it, which
// later containers pack onto too. A type that failed to launch in a zone
// is not bought there again until its backoff passes. A booted host whose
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
		if h.phase == PhaseReady && h.containers == 0 && !leaving[h.id] && now.Sub(pick.Later(h.idleSince, d.since)) >= limits.placeWithin {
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
		return !leaving[h.id] && d.at.admits(h.region, h.zone, h.zoneID) && h.free.fits(size) &&
			(!h.legacy || h.id == pick.Value(d.ranOn))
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
		if i, ran := byID[pick.Value(d.ranOn)]; ran && hosts[i].open() && takes(hosts[i], d, size) {
			best = i
		} else {
			for i, h := range hosts {
				if h.open() && takes(h, d, size) && (best < 0 || cmp.Or(cmp.Compare(h.fullness(size), hosts[best].fullness(size)),
					cmp.Compare(h.id.String(), hosts[best].id.String())) < 0) {
					best = i
				}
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
		offer, wait, failed := poolOffer(p, now, d, size, in, limits.failures)
		if wait != WaitNone {
			waits[n].Wait = new(wait)
			if failed != nil {
				waits[n].Host = new(HostID(*failed))
			}
			continue
		}
		id, err := uuid.NewV7()
		if err != nil {
			return poolPlan{}, fmt.Errorf("name a host: %w", err)
		}
		in.QuotaUsed[offer.Quota] += offer.Type.VCPUs()
		plan.buys = append(plan.buys, poolBuy{host: id, offer: offer})
		room := poolRoomOf(offer.Type, offer.Usable)
		hosts = append(hosts, poolHost{
			id: id, region: offer.Region, zone: offer.Zone, zoneID: offer.ZoneID, phase: PhaseRequested, size: room, free: room,
		})
		byID[id] = len(hosts) - 1
		place(n, len(hosts)-1, size)
	}
	plan.waits = waits
	for _, h := range hosts[:len(hosts)-len(plan.buys)] {
		switch {
		case leaving[h.id] || h.containers > 0 || h.held > 0 || placed[h.id] > 0:
		case h.phase == PhaseRequested:
			plan.cancels = append(plan.cancels, h.id)
		case h.phase == PhaseReady && now.Sub(h.idleSince) >= poolIdle:
			plan.drains = append(plan.drains, h.id)
		}
	}
	return plan, nil
}

// poolOffer is the smallest pool type that takes a container of size, in
// a zone d admits, cheapest first among types of that size, leaving out a
// type and zone whose launches are backing off. When only those are left
// it is a cooldown wait on the failure that ends first.
func poolOffer(p Policy, now time.Time, d databaseDemand, size DatabaseSize, in OfferInputs,
	failures map[poolKey]poolFailures,
) (FleetOffer, CapacityWait, *uuid.UUID) {
	if d.at.region != "" {
		network, served := in.Networks[d.at.region]
		if !served {
			return FleetOffer{}, WaitNoOffer, nil
		}
		in.Networks = map[string]Network{d.at.region: network}
	}
	need := Requirement{Region: d.region, Zone: d.at.zone, CPUMillis: size.CPUMillis, MemoryBytes: size.MemoryBytes, Database: true}
	backingOff := func(o FleetOffer) bool {
		return now.Before(failures[poolKey{o.Type.Name, o.Region, o.Zone}].retryAt())
	}
	ranked := func(in OfferInputs) []FleetOffer {
		offers := slices.DeleteFunc(RankOffers(p, need, false, in), func(o FleetOffer) bool {
			return !d.at.admits(o.Region, o.Zone, o.ZoneID) || !poolRoomOf(o.Type, o.Usable).fits(size)
		})
		slices.SortStableFunc(offers, func(a, b FleetOffer) int { return cmp.Compare(a.Type.VCPUs(), b.Type.VCPUs()) })
		return offers
	}
	offers := ranked(in)
	if launchable := slices.DeleteFunc(slices.Clone(offers), backingOff); len(launchable) > 0 {
		return launchable[0], WaitNone, nil
	}
	if len(offers) > 0 {
		first := slices.MinFunc(offers, func(a, b FleetOffer) int {
			return failures[poolKey{a.Type.Name, a.Region, a.Zone}].retryAt().Compare(failures[poolKey{b.Type.Name, b.Region, b.Zone}].retryAt())
		})
		return FleetOffer{}, WaitCooldown, new(failures[poolKey{first.Type.Name, first.Region, first.Zone}].host)
	}
	offered := func(relax func(*OfferInputs)) bool {
		relaxed := in
		relax(&relaxed)
		return len(ranked(relaxed)) > 0
	}
	switch {
	case offered(func(in *OfferInputs) { in.Cooldowns = nil }):
		return FleetOffer{}, WaitCooldown, nil
	case offered(func(in *OfferInputs) { in.Quotas = nil }):
		return FleetOffer{}, WaitQuota, nil
	}
	return FleetOffer{}, WaitNoOffer, nil
}

func (ps *fleetPass) pool(a account, rows []PlannerHostsRow, pending []databaseDemand, in OfferInputs, others []FleetHost) (map[QuotaKey]int64, error) {
	planned := make(map[uuid.UUID]bool, len(pending))
	for _, d := range pending {
		planned[d.container] = true
	}
	held := make([]FleetHost, 0, len(rows))
	var hosts []poolHost
	for _, row := range rows {
		h := fleetHostOf(row, ps.r.now)
		held = append(held, h)
		if !slices.Contains([]Phase{PhaseRequested, PhaseProvisioning, PhaseBooting, PhaseJoining, PhaseReady}, Phase(row.Phase)) {
			continue
		}
		t, _ := CatalogTypeNamed(row.InstanceType)
		host := poolHost{
			id: row.ID, region: row.Region, zone: row.AvailabilityZone, zoneID: row.AvailabilityZoneID,
			phase: Phase(row.Phase), serving: h.State == FleetServing, legacy: !t.DatabasePool, containers: int(row.Containers),
			idleSince: pick.Later(row.PhaseAt, ps.r.poolStopped[row.ID]), size: poolRoomOf(t, h.Usable),
		}
		host.free = host.size
		host.free.cpu, host.free.memory = host.size.cpu-h.Load.CPUMillis, host.size.memory-h.Load.MemoryBytes
		host.free.slots -= len(row.DatabaseSizes)
		for _, c := range ps.r.poolHeld[row.ID] {
			if s, sold := DatabaseSizeNamed(c.Size); sold && !planned[c.ID] {
				host.free, host.held = host.free.less(s), host.held+1
			}
		}
		hosts = append(hosts, host)
	}
	used := QuotaUse(held, FleetCatalog())
	in.QuotaUsed = QuotaUse(slices.Concat(others, held), FleetCatalog())
	plan, err := planPool(ps.p, ps.r.now, hosts, pending, in, poolLimits{
		maxHosts: ps.c.fleet.MaxDatabaseHosts, placeWithin: ps.c.fleet.DatabasePlaceTimeout, blockVolumes: a.blockVolumes,
		failures: ps.r.poolFailed,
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
