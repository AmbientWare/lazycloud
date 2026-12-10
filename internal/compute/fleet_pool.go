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

// A Spot pool that took back spotReclaims pool hosts within
// spotReclaimWindow is bought no pool host until the window passes, so
// standbys there run on demand instead of being rebuilt again and again.
// Room held on Spot for a node that did not move into it is held again
// only after the same window.
const (
	spotReclaims      = 2
	spotReclaimWindow = time.Hour
)

// spotHold is where a node that runs on demand stands with the room held
// for it on Spot: its container has placeWithin from heldAt, when a serving
// Spot host first held room for it, to move there. After that the room is
// released and the node waits spotReclaimWindow before it is held room
// again, so a node that never moves keeps no Spot host up.
type spotHold struct {
	heldAt time.Time
}

func (h spotHold) backsOff(now time.Time, placeWithin time.Duration) bool {
	waited := now.Sub(h.heldAt)
	return !h.heldAt.IsZero() && waited >= placeWithin && waited < placeWithin+spotReclaimWindow
}

// next is the hold to keep after a pass that held room for the node on a
// serving Spot host, or did not.
func (h spotHold) next(now time.Time, placeWithin time.Duration, held bool) spotHold {
	switch {
	case h.backsOff(now, placeWithin):
		return h
	case !held:
		return spotHold{}
	case h.heldAt.IsZero() || now.Sub(h.heldAt) >= placeWithin:
		return spotHold{heldAt: now}
	}
	return h
}

// poolKey is what a pool host is bought as.
type poolKey struct {
	instanceType, region, zone string
	market                     Market
}

func poolKeyOf(o FleetOffer) poolKey { return poolKey{o.Type.Name, o.Region, o.Zone, o.Market} }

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
		out[poolKey{r.InstanceType, r.Region, r.AvailabilityZone, Market(r.Market)}] = poolFailures{
			count: int(r.Failures), last: r.FailedAt, host: r.HostID, failure: Failure(r.Failure), message: r.Message,
		}
	}
	return out, nil
}

func readSpotReclaims(ctx context.Context, q *Queries) (map[poolKey]bool, error) {
	rows, err := q.PoolSpotReclaims(ctx, PoolSpotReclaimsParams{WindowSeconds: spotReclaimWindow.Seconds(), MinReclaims: spotReclaims})
	if err != nil {
		return nil, fmt.Errorf("read the Spot pools that keep taking database pool hosts back: %w", err)
	}
	out := make(map[poolKey]bool, len(rows))
	for _, r := range rows {
		out[poolKey{r.InstanceType, r.Region, r.AvailabilityZone, MarketSpot}] = true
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
		if f, failed := failures[poolKey{c.InstanceType, c.Region, c.AvailabilityZone, Market(c.Market)}]; failed {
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
	reclaimed    map[poolKey]bool
}

type databaseDemand struct {
	connection *uuid.UUID
	container  uuid.UUID
	size       string
	since      time.Time
	region     string
	at         databasePlace
	// spot is set on a node that may run on a Spot pool host.
	spot bool
	// bought is the host the planner packed the container onto, and ranOn
	// the host its database's previous container ran on.
	bought, ranOn *uuid.UUID
	// seeks is set on a container that runs on demand and is only held
	// room on Spot.
	seeks bool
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
	instanceType         string
	region, zone, zoneID string
	phase                Phase
	market               Market
	serving              bool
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
	// spotRoom is the serving Spot host that holds room for each container
	// running on demand that may run on Spot.
	spotRoom map[uuid.UUID]uuid.UUID
}

// planPool packs pending database containers onto pool hosts: each keeps
// the host it was given while that host still takes it, then goes to the
// host its database last ran on, then to the fullest serving or coming
// host in its zone that fits it by CPU, memory and volume slots, and
// otherwise to a new host of the smallest pool type that fits it, which
// later containers pack onto too. A node that may run on Spot goes to a
// Spot host first, one bought for it when none takes it, and to an
// on-demand host only when that smallest type cannot be bought on Spot;
// any other node never goes to a Spot host. A type that failed to launch
// in a zone and market is not bought there again until its backoff
// passes. A booted host whose container was not placed on it within
// placeWithin ends; an empty host drains after poolIdle, and one not yet
// launched is cancelled.
//
// After those, each node that runs on demand and may run on Spot is held
// room on a Spot host, one bought for it when none has room, and never in
// a pool that keeps taking its hosts back. Its container moves only once
// that host serves, so no node leaves on demand for Spot that never came.
// The caller leaves out a node whose spotHold backs off.
func planPool(p Policy, now time.Time, hosts []poolHost, demand []databaseDemand, in OfferInputs, limits poolLimits) (poolPlan, error) {
	plan := poolPlan{spotRoom: map[uuid.UUID]uuid.UUID{}}
	var pending, seekers []databaseDemand
	for _, d := range demand {
		if d.seeks {
			seekers = append(seekers, d)
		} else {
			pending = append(pending, d)
		}
	}
	slices.SortStableFunc(pending, func(a, b databaseDemand) int { return a.since.Compare(b.since) })
	slices.SortStableFunc(seekers, func(a, b databaseDemand) int { return a.since.Compare(b.since) })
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
			(h.market != MarketSpot || d.spot)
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
	fullest := func(d databaseDemand, size DatabaseSize, market Market) int {
		best := -1
		for i, h := range hosts {
			if h.market != market || !h.open() || !takes(h, d, size) ||
				d.seeks && limits.reclaimed[poolKey{h.instanceType, h.region, h.zone, h.market}] {
				continue
			}
			if best < 0 || cmp.Or(boolOrder(h.id != pick.Value(d.ranOn), hosts[best].id != pick.Value(d.ranOn)),
				cmp.Compare(h.fullness(size), hosts[best].fullness(size)), cmp.Compare(h.id.String(), hosts[best].id.String())) < 0 {
				best = i
			}
		}
		return best
	}
	offerFor := func(d databaseDemand, size DatabaseSize) (FleetOffer, CapacityWait, *uuid.UUID) {
		switch {
		case !limits.blockVolumes:
			return FleetOffer{}, WaitNoOffer, nil
		case live+len(plan.buys) >= limits.maxHosts:
			return FleetOffer{}, WaitLimit, nil
		}
		return poolOffer(p, now, d, size, in, limits)
	}
	buy := func(offer FleetOffer) (int, error) {
		id, err := uuid.NewV7()
		if err != nil {
			return 0, fmt.Errorf("name a host: %w", err)
		}
		in.QuotaUsed[offer.Quota] += offer.Type.VCPUs()
		plan.buys = append(plan.buys, poolBuy{host: id, offer: offer})
		room := poolRoomOf(offer.Type, offer.Usable)
		hosts = append(hosts, poolHost{
			id: id, instanceType: offer.Type.Name, region: offer.Region, zone: offer.Zone, zoneID: offer.ZoneID,
			phase: PhaseRequested, market: offer.Market, size: room, free: room,
		})
		byID[id] = len(hosts) - 1
		return len(hosts) - 1, nil
	}
	for n, d := range pending {
		if settled[n] {
			continue
		}
		waits[n] = ContainerWait{Container: d.container, Wait: new(WaitNoOffer)}
		size, sold := DatabaseSizeNamed(d.size)
		if !sold {
			continue
		}
		first := MarketOnDemand
		if d.spot {
			first = MarketSpot
		}
		best := fullest(d, size, first)
		var offer FleetOffer
		var wait CapacityWait
		var failed *uuid.UUID
		if best < 0 {
			offer, wait, failed = offerFor(d, size)
			if d.spot && (wait != WaitNone || offer.Market != MarketSpot) {
				best = fullest(d, size, MarketOnDemand)
			}
		}
		switch {
		case best >= 0:
			place(n, best, size)
			continue
		case wait != WaitNone:
			waits[n].Wait, waits[n].Host = new(wait), (*HostID)(failed)
			continue
		}
		i, err := buy(offer)
		if err != nil {
			return poolPlan{}, err
		}
		place(n, i, size)
	}
	plan.waits = waits
	for _, d := range seekers {
		size, sold := DatabaseSizeNamed(d.size)
		if !sold {
			continue
		}
		i := fullest(d, size, MarketSpot)
		if i < 0 {
			offer, wait, _ := offerFor(d, size)
			if wait != WaitNone || offer.Market != MarketSpot {
				continue
			}
			var err error
			if i, err = buy(offer); err != nil {
				return poolPlan{}, err
			}
		}
		hosts[i].free = hosts[i].free.less(size)
		placed[hosts[i].id]++
		if hosts[i].serving {
			plan.spotRoom[d.container] = hosts[i].id
		}
	}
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
// a zone d admits, on Spot before on demand for a node that may run on
// Spot and then cheapest first, leaving out a pool whose launches are
// backing off or that keeps taking its hosts back. When only pools backing
// off are left it is a cooldown wait on the failure that ends first.
func poolOffer(p Policy, now time.Time, d databaseDemand, size DatabaseSize, in OfferInputs, limits poolLimits) (FleetOffer, CapacityWait, *uuid.UUID) {
	if d.at.region != "" {
		network, served := in.Networks[d.at.region]
		if !served {
			return FleetOffer{}, WaitNoOffer, nil
		}
		in.Networks = map[string]Network{d.at.region: network}
	}
	need := Requirement{
		Region: d.region, Zone: d.at.zone, Preemptible: d.spot, CPUMillis: size.CPUMillis, MemoryBytes: size.MemoryBytes, Database: true,
	}
	retryAt := func(o FleetOffer) time.Time { return limits.failures[poolKeyOf(o)].retryAt() }
	backingOff := func(o FleetOffer) bool { return now.Before(retryAt(o)) }
	ranked := func(in OfferInputs) []FleetOffer {
		offers := slices.DeleteFunc(RankOffers(p, need, false, in), func(o FleetOffer) bool {
			return limits.reclaimed[poolKeyOf(o)] || !d.at.admits(o.Region, o.Zone, o.ZoneID) || !poolRoomOf(o.Type, o.Usable).fits(size)
		})
		slices.SortStableFunc(offers, func(a, b FleetOffer) int {
			return cmp.Or(cmp.Compare(a.Type.VCPUs(), b.Type.VCPUs()), boolOrder(a.Market != MarketSpot, b.Market != MarketSpot))
		})
		return offers
	}
	offers := ranked(in)
	if launchable := slices.DeleteFunc(slices.Clone(offers), backingOff); len(launchable) > 0 {
		return launchable[0], WaitNone, nil
	}
	if len(offers) > 0 {
		first := slices.MinFunc(offers, func(a, b FleetOffer) int { return retryAt(a).Compare(retryAt(b)) })
		return FleetOffer{}, WaitCooldown, new(limits.failures[poolKeyOf(first)].host)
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

func (ps *fleetPass) pool(a account, rows []PlannerHostsRow, demand []databaseDemand, in OfferInputs, others []FleetHost) (map[QuotaKey]int64, error) {
	planned := make(map[uuid.UUID]bool, len(demand))
	for _, d := range demand {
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
			id: row.ID, instanceType: row.InstanceType, region: row.Region, zone: row.AvailabilityZone, zoneID: row.AvailabilityZoneID,
			phase: Phase(row.Phase), market: h.Market, serving: h.State == FleetServing, containers: int(row.Containers),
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
	plan, err := planPool(ps.p, ps.r.now, hosts, demand, in, poolLimits{
		maxHosts: ps.c.fleet.MaxDatabaseHosts, placeWithin: ps.c.fleet.DatabasePlaceTimeout, blockVolumes: a.blockVolumes,
		failures: ps.r.poolFailed, reclaimed: ps.r.poolReclaimed,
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
	maps.Copy(ps.spotRoom, plan.spotRoom)
	return used, nil
}

func quotasLess(quotas []VCPUQuota, used map[QuotaKey]int64) []VCPUQuota {
	out := slices.Clone(quotas)
	for i := range out {
		out[i].VCPUs -= used[out[i].Key]
	}
	return out
}
