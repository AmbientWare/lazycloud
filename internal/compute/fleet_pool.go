package compute

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const poolIdle = 5 * time.Minute

const (
	launchBackoff    = time.Minute
	launchBackoffMax = 30 * time.Minute
	launchMemory     = 6 * time.Hour
)

const (
	spotReclaims      = 2
	spotReclaimWindow = time.Hour
)

type spotHold struct {
	heldAt time.Time
}

func (h spotHold) backsOff(now time.Time, placeWithin time.Duration) bool {
	waited := now.Sub(h.heldAt)
	return !h.heldAt.IsZero() && waited >= placeWithin && waited < placeWithin+spotReclaimWindow
}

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

type poolKey struct {
	instanceType, region, zone string
	market                     Market
}

func poolKeyOf(o FleetOffer) poolKey { return poolKey{o.Type.Name, o.Region, o.Zone, o.Market} }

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

type DatabaseHostFailure struct {
	Failure  Failure
	Message  string
	FailedAt time.Time
	RetryAt  time.Time
}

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
	hostRoom     int
	placeWithin  time.Duration
	blockVolumes bool
	failures     map[poolKey]poolFailures
	reclaimed    map[poolKey]bool
}

type databaseDemand struct {
	connection    *uuid.UUID
	container     uuid.UUID
	size          string
	since         time.Time
	region        string
	at            databasePlace
	spot          bool
	bought, ranOn *uuid.UUID
	seeks         bool
	volume        poolVolume
}

type poolVolume struct {
	held     bool
	attached uuid.UUID
}

func (v poolVolume) slots(host uuid.UUID) int {
	if !v.held || v.attached == host {
		return 0
	}
	return 1
}

type databasePlace struct {
	region, zone, avoidZone string
}

func (at databasePlace) admits(region, zone, zoneID string) bool {
	return (at.region == "" || at.region == region) && (at.zone == "" || at.zone == zone || at.zone == zoneID) &&
		(at.avoidZone == "" || (at.avoidZone != zone && at.avoidZone != zoneID))
}

type poolRoom struct {
	cpu    cpu.Millis
	memory int64
	slots  int
}

func (r poolRoom) fits(s billing.DatabaseSize, slots int) bool {
	return r.cpu >= s.CPUMillis && r.memory >= s.MemoryBytes && r.slots >= slots
}

func (r poolRoom) less(s billing.DatabaseSize, slots int) poolRoom {
	return poolRoom{cpu: r.cpu - s.CPUMillis, memory: r.memory - s.MemoryBytes, slots: r.slots - slots}
}

func poolRoomOf(usable FleetCapacity) poolRoom {
	return poolRoom{cpu: usable.CPUMillis, memory: usable.MemoryBytes, slots: BlockVolumeSlots}
}

type poolHost struct {
	id                   uuid.UUID
	instanceType         string
	region, zone, zoneID string
	phase                Phase
	market               Market
	serving              bool
	containers, held     int
	idleSince            time.Time
	size, free           poolRoom
}

func (h poolHost) key() poolKey { return poolKey{h.instanceType, h.region, h.zone, h.market} }

func (h poolHost) open() bool { return h.phase != PhaseReady || h.serving }

func (h poolHost) fullness(s billing.DatabaseSize) float64 {
	after := h.free.less(s, 0)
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
	spotRoom                  map[uuid.UUID]uuid.UUID
}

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
	take := func(i int, d databaseDemand, size billing.DatabaseSize) {
		hosts[i].free = hosts[i].free.less(size, d.volume.slots(hosts[i].id))
		placed[hosts[i].id]++
	}
	place := func(n, i int, size billing.DatabaseSize) {
		take(i, pending[n], size)
		waits[n] = ContainerWait{Container: pending[n].container, Host: new(HostID(hosts[i].id))}
		if !hosts[i].serving {
			waits[n].Wait = new(WaitProvisioning)
		}
		settled[n] = true
	}
	takes := func(h poolHost, d databaseDemand, size billing.DatabaseSize) bool {
		return !leaving[h.id] && d.at.admits(h.region, h.zone, h.zoneID) && h.free.fits(size, d.volume.slots(h.id)) &&
			(h.market != MarketSpot || d.spot)
	}
	for n, d := range pending {
		size, sold := billing.DatabaseSizeNamed(d.size)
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
	fullest := func(d databaseDemand, size billing.DatabaseSize, market Market) int {
		best := -1
		for i, h := range hosts {
			if h.market != market || !h.open() || !takes(h, d, size) ||
				d.seeks && limits.reclaimed[h.key()] {
				continue
			}
			if best < 0 || cmp.Or(boolOrder(h.id != pick.Value(d.ranOn), hosts[best].id != pick.Value(d.ranOn)),
				cmp.Compare(h.fullness(size), hosts[best].fullness(size)), cmp.Compare(h.id.String(), hosts[best].id.String())) < 0 {
				best = i
			}
		}
		return best
	}
	offerFor := func(d databaseDemand, size billing.DatabaseSize) (FleetOffer, CapacityWait, *uuid.UUID) {
		switch {
		case !limits.blockVolumes:
			return FleetOffer{}, WaitNoOffer, nil
		case live+len(plan.buys) >= limits.hostRoom:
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
		room := poolRoomOf(offer.Usable)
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
		size, sold := billing.DatabaseSizeNamed(d.size)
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
		size, sold := billing.DatabaseSizeNamed(d.size)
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
		take(i, d, size)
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

func poolOffer(p Policy, now time.Time, d databaseDemand, size billing.DatabaseSize, in OfferInputs, limits poolLimits) (FleetOffer, CapacityWait, *uuid.UUID) {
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
			room, slots := poolRoomOf(o.Usable), d.volume.slots(uuid.Nil)
			return limits.reclaimed[poolKeyOf(o)] || !d.at.admits(o.Region, o.Zone, o.ZoneID) || !room.fits(size, slots) ||
				o.Type.SharedOnly && !room.less(size, slots).fits(size, slots)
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

func (ps *fleetPass) pool(a account, rows []PlannerHostsRow, demand []databaseDemand, in OfferInputs, others []FleetHost, hostRoom int) (used map[QuotaKey]int64, roomLeft int, err error) {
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
		host := poolHost{
			id: row.ID, instanceType: row.InstanceType, region: row.Region, zone: row.AvailabilityZone, zoneID: row.AvailabilityZoneID,
			phase: Phase(row.Phase), market: h.Market, serving: h.State == FleetServing, containers: int(row.Containers),
			idleSince: pick.Later(row.PhaseAt, ps.r.poolStopped[row.ID]), size: poolRoomOf(h.Usable),
		}
		host.free = host.size
		host.free.cpu, host.free.memory = host.size.cpu-h.Load.CPUMillis, host.size.memory-h.Load.MemoryBytes
		host.free.slots -= int(row.BlockVolumes)
		for _, c := range ps.r.poolHeld[row.ID] {
			if s, sold := billing.DatabaseSizeNamed(c.Size); sold && !planned[c.ID] {
				host.free, host.held = host.free.less(s, poolVolume{held: c.Volume, attached: c.Attached}.slots(row.ID)), host.held+1
			}
		}
		hosts = append(hosts, host)
	}
	used = QuotaUse(held, FleetCatalog())
	in.QuotaUsed = QuotaUse(slices.Concat(others, held), FleetCatalog())
	plan, err := planPool(ps.p, ps.r.now, hosts, demand, in, poolLimits{
		hostRoom: hostRoom, placeWithin: ps.c.fleet.DatabasePlaceTimeout, blockVolumes: a.blockVolumes,
		failures: ps.r.poolFailed, reclaimed: ps.r.poolReclaimed,
	})
	if err != nil {
		return nil, 0, err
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
	roomLeft = hostRoom - len(held) - len(plan.buys)
	databaseWillRetry := slices.ContainsFunc(plan.waits, func(w ContainerWait) bool { return w.Wait != nil && *w.Wait == WaitCooldown })
	if databaseWillRetry {
		roomLeft--
	}
	return used, roomLeft, nil
}

func quotasLess(quotas []VCPUQuota, used map[QuotaKey]int64) []VCPUQuota {
	out := slices.Clone(quotas)
	for i := range out {
		out[i].VCPUs -= used[out[i].Key]
	}
	return out
}
