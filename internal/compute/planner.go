package compute

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	demandBatch    = 2000
	planExpiry     = 5 * time.Minute
	planRefresh    = time.Minute
	preparingLimit = 15 * time.Minute
	ownerPlatform  = string(KindPlatform)
)

// CapacityWait says why a pending container waits for compute, or why a
// market falls short.
type CapacityWait string

const (
	WaitNone         CapacityWait = ""
	WaitProvisioning CapacityWait = "provisioning"
	WaitLimit        CapacityWait = "limit"
	WaitBatch        CapacityWait = "batch"
	WaitDeferred     CapacityWait = "deferred"
	WaitDemand       CapacityWait = "demand"
	WaitKeep         CapacityWait = "keep"
	WaitReturning    CapacityWait = "returning"
	WaitCooldown     CapacityWait = "cooldown"
	// WaitQuota means the vCPU quotas leave no room for an offer that could.
	WaitQuota     CapacityWait = "quota"
	WaitMargin    CapacityWait = "margin"
	WaitProcessor CapacityWait = "processor"
	WaitNoOffer   CapacityWait = "no_offer"
)

func (w CapacityWait) OperatorMessage() string {
	switch w {
	case WaitNone:
		return ""
	case WaitProvisioning:
		return "a host is being bought for it"
	case WaitLimit:
		return "fleet host limit reached"
	case WaitBatch:
		return "purchases wait for arrivals to settle"
	case WaitDeferred:
		return "growth continues next pass"
	case WaitDemand:
		return "headroom waits for pending work"
	case WaitKeep:
		return "headroom taken by work is replaced after the keep window"
	case WaitReturning:
		return "reserves wait for hosts to return"
	case WaitCooldown:
		return "offers cooling after refusals"
	case WaitQuota:
		return "vCPU quota reached"
	case WaitMargin:
		return "no offer keeps the purchase margin"
	case WaitProcessor:
		return "no type has the processor its memory snapshot was taken on"
	case WaitNoOffer:
	}
	return "no offer fits"
}

func (w CapacityWait) CustomerMessage() string {
	switch w {
	case WaitNone:
		return ""
	case WaitProvisioning:
		return "a machine is starting for it"
	case WaitProcessor:
		return "a memory snapshot restores only on the kind of processor it was taken on, and no machine it may run on has one"
	case WaitLimit, WaitBatch, WaitDeferred, WaitDemand, WaitKeep, WaitReturning, WaitCooldown, WaitQuota, WaitMargin, WaitNoOffer:
	}
	return "no machine that fits is available yet"
}

// PlanResult summarizes one planning pass.
type PlanResult struct {
	// Skipped means another planner held the capacity lock.
	Skipped                                                bool
	Requested, Resumed, Returned, Drained, Retired, Failed int
	Limited                                                int
	// BatchWait is how long the purchases the pass held wait for arrivals
	// to settle; the planner runs again once it passes.
	BatchWait time.Duration
}

// Plan is the fleet planning pass. Under the capacity lock and in one
// transaction it reads one snapshot of hosts, pending demand, cooldowns,
// prices, quotas, accounts and the published markets; decides with
// PlanFleet for each account the fleet runs in; and writes the intents the
// launcher, the reserve actuator and host sessions carry out, the container
// waits and the published plan. EC2 calls run outside it.
func (c *Compute) Plan(ctx context.Context, logger *slog.Logger) (PlanResult, error) {
	if err := c.refreshStaleSpotPrices(ctx, logger); err != nil {
		return PlanResult{}, err
	}
	var pass *fleetPass
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		pass = nil
		q := c.queries.WithTx(tx)
		lock, err := q.LockFleet(ctx)
		if err != nil {
			return fmt.Errorf("lock fleet: %w", err)
		}
		if !lock.Locked {
			return nil
		}
		if err := q.ShareConnections(ctx); err != nil {
			return fmt.Errorf("lock connections: %w", err)
		}
		p := DefaultPolicy()
		read, err := c.readFleet(ctx, q, p, lock.Now)
		if err != nil {
			return err
		}
		pass = newFleetPass(c, p, read)
		if err := pass.decide(); err != nil {
			return err
		}
		return pass.write(ctx, tx, q)
	})
	if err != nil {
		return PlanResult{}, fmt.Errorf("plan fleet: %w", err)
	}
	if pass == nil {
		return PlanResult{Skipped: true}, nil
	}
	pass.log(ctx, logger)
	pass.trace(ctx)
	return pass.result, nil
}

func (c *Compute) refreshStaleSpotPrices(ctx context.Context, logger *slog.Logger) error {
	stale, err := c.queries.SpotPricesStale(ctx, spotPriceFresh.Seconds())
	if err != nil {
		return fmt.Errorf("read spot price freshness: %w", err)
	}
	if !stale || !c.claimStaleRefresh() {
		return nil
	}
	if _, _, failed, err := c.refreshPrices(ctx, logger); err != nil || failed != nil {
		logger.WarnContext(ctx, "spot prices stale for planning", "error", errors.Join(err, failed))
	}
	return nil
}

func (c *Compute) claimStaleRefresh() bool {
	last := c.staleRefresh.Load()
	return time.Since(time.Unix(0, last)) >= SpotPriceInterval && c.staleRefresh.CompareAndSwap(last, time.Now().UnixNano())
}

func (ps *fleetPass) trace(ctx context.Context) {
	for _, d := range ps.decisions {
		_, span := telemetry.StartFor(ctx, d.traceparent, "compute.capacity", trace.WithAttributes(telemetry.Container(d.container.String()), attribute.String("lazycloud.wait", d.wait.wait)))
		if d.wait.host != uuid.Nil {
			span.SetAttributes(telemetry.Host(d.wait.host.String()))
		}
		span.End()
	}
}

func unusedPolicy(p Policy) Policy {
	p.Spot, p.OnDemand, p.GPU, p.Keep = MarketReserve{}, MarketReserve{}, nil, 0
	return p
}

type fleetPass struct {
	c         *Compute
	p         Policy
	r         fleetRead
	rows      map[HostID]PlannerHostsRow
	waits     map[uuid.UUID]waitRow
	spotRoom  map[uuid.UUID]uuid.UUID
	traces    map[uuid.UUID]pendingTrace
	w         fleetWrites
	reasons   map[uuid.UUID]ActionReason
	result    PlanResult
	notes     []note
	decisions []capacityDecision
}

type capacityDecision struct {
	traceparent string
	container   uuid.UUID
	wait        waitRow
}

type note struct {
	msg   string
	attrs []any
}

type waitRow struct {
	wait string
	host uuid.UUID
}

type pendingTrace struct {
	traceparent string
	bought      uuid.UUID
	wait        string
}

type fleetWrites struct {
	stuck, drains, unneeded, retirePreparing, retires, returns, hibernate []uuid.UUID
	unplaced                                                              []uuid.UUID
	handBacks, lends                                                      []uuid.UUID
	buys                                                                  []requestedHost
	resumes                                                               []uuid.UUID
	cools                                                                 []coolRow
	markets                                                               []marketRow
}

type requestedHost struct {
	ID                 uuid.UUID     `json:"id"`
	Kind               HostKind      `json:"kind"`
	ConnectionID       *uuid.UUID    `json:"connection_id"`
	CPUMillis          cpu.Millis    `json:"cpu_millis"`
	MemoryBytes        int64         `json:"memory_bytes"`
	GPUType            string        `json:"gpu_type"`
	GPUCount           int           `json:"gpu_count"`
	Processor          cpu.Processor `json:"processor"`
	Region             string        `json:"region"`
	AvailabilityZone   string        `json:"availability_zone"`
	AvailabilityZoneID string        `json:"availability_zone_id"`
	InstanceType       string        `json:"instance_type"`
	Market             Market        `json:"market"`
	HourlyMicros       int64         `json:"hourly_micros"`
	ReserveMode        *ReserveMode  `json:"reserve_mode"`
	Replaces           *uuid.UUID    `json:"replaces"`
	HoldsCPUMillis     *cpu.Millis   `json:"holds_cpu_millis"`
	HoldsMemoryBytes   *int64        `json:"holds_memory_bytes"`
	HoldsDisks         *int          `json:"holds_disks"`
	MarginWaived       bool          `json:"margin_waived"`
	DatabasePool       bool          `json:"database_pool"`
}

type coolRow struct {
	connectionKey, region, instanceType, reason string
	market                                      Market
}

func newFleetPass(c *Compute, p Policy, r fleetRead) *fleetPass {
	ps := &fleetPass{c: c, p: p, r: r, rows: map[HostID]PlannerHostsRow{}, waits: map[uuid.UUID]waitRow{}, spotRoom: map[uuid.UUID]uuid.UUID{}, reasons: map[uuid.UUID]ActionReason{}}
	for _, h := range r.hosts {
		ps.rows[HostID(h.ID)] = h
	}
	for _, g := range r.pending {
		for _, id := range g.Ids {
			ps.waits[id] = waitRow{}
		}
	}
	for _, err := range r.unreadable {
		ps.note("stored market plan skipped", "error", err)
	}
	return ps
}

func (ps *fleetPass) decide() error {
	groups, databases, err := pendingGroups(ps.r.pending)
	if err != nil {
		return err
	}
	ps.traces = map[uuid.UUID]pendingTrace{}
	for _, r := range ps.r.pending {
		for n, id := range r.Ids {
			if n < len(r.Traceparents) && n < len(r.Bought) {
				ps.traces[id] = pendingTrace{traceparent: r.Traceparents[n], bought: r.Bought[n]}
			}
		}
	}
	for _, s := range ps.r.poolSeekers {
		if !s.Seeks || spotHoldOf(s).backsOff(ps.r.now, ps.c.fleet.DatabasePlaceTimeout) {
			continue
		}
		databases = append(databases, databaseDemand{
			connection: s.ConnectionID, container: s.ID, size: s.Size, since: s.CreatedAt, region: s.Region,
			at:   databasePlace{region: s.DatabaseRegion, zone: s.DatabaseZone, avoidZone: s.DatabaseAvoidZone},
			spot: true, seeks: true, volume: poolVolume{held: s.Volume},
		})
	}
	for _, a := range ps.r.accounts {
		if !a.hosting {
			continue
		}
		if err := ps.account(a, groups, databases); err != nil {
			return err
		}
	}
	return nil
}

func (ps *fleetPass) account(a account, groups []pendingGroup, databases []databaseDemand) error {
	now := ps.r.now
	var hosts []FleetHost
	var failed, bound []PlannerHostsRow
	for _, row := range ps.r.hosts {
		if !a.owns(row.ConnectionID) {
			continue
		}
		if row.DatabasePool {
			bound = append(bound, row)
			continue
		}
		if stuckPreparing(row, now) {
			ps.w.stuck = append(ps.w.stuck, row.ID)
			failed = append(failed, row)
			continue
		}
		if agentRefusedStop(row) && row.Containers == 0 && now.Sub(row.PhaseAt) < ps.c.fleet.CapacityCooldown {
			failed = append(failed, row)
		}
		hosts = append(hosts, fleetHostOf(row, now))
	}
	var pending []DemandGroup
	for _, g := range groups {
		if a.owns(g.connection) && !a.databasesOnly {
			pending = append(pending, g.group)
		}
	}
	databases = slices.DeleteFunc(slices.Clone(databases), func(d databaseDemand) bool { return !a.owns(d.connection) })
	if len(hosts) == 0 && len(pending) == 0 && len(bound) == 0 && len(databases) == 0 && !a.inUse {
		return nil
	}
	p, holds := ps.p, ps.holds(a)
	if !a.inUse {
		p, holds = unusedPolicy(p), nil
	}
	in := ps.r.inputs(ps.c.fleet, a, hosts)
	held, reserves := 0, 0
	for _, h := range hosts {
		if h.reserve() {
			reserves++
		}
		if !h.reserve() || h.State == FleetPreparing || h.State == FleetStopping {
			held++
		}
	}
	pooled, hostRoom, err := ps.pool(a, bound, databases, in, hosts, ps.c.fleet.MaxHosts-held)
	if err != nil {
		return err
	}
	in.Quotas = quotasLess(in.Quotas, pooled)
	var unproven []OfferCooldown
	for _, row := range failed {
		unproven = append(unproven, OfferCooldown{
			Region: row.Region, InstanceType: row.InstanceType, Market: marketOf(row.Market), Until: now.Add(ps.c.fleet.CapacityCooldown),
		})
	}
	in.Cooldowns = append(in.Cooldowns, unproven...)
	ps.cool(a.key(), unproven, "its host could not prove a stop into the reserve")
	recent, started, burst, arrived, disks := shapesByMarket(ps.r.recent[a.key()])
	s := FleetSnapshot{
		Now: now, Hosts: hosts, Pending: pending, Recent: recent, RecentDisks: disks, Started: started, Burst: burst, Arrived: arrived, Offers: in,
		HostRoom: max(0, hostRoom), ReserveRoom: max(0, ps.c.fleet.MaxHosts-reserves), BatchWait: ps.r.batchWaits[a.key()],
		Holds: holds, AtLossSpent: ps.r.atLossSpent,
	}
	plan, cools := planOwner(p, s, ps.c.fleet.CapacityCooldown)
	ps.cool(a.key(), cools, "the host bought for a container could not take it")
	bought, err := ps.apply(plan, a)
	if err != nil {
		return err
	}
	ps.settleWaits(plan, bought)
	ps.result.BatchWait = max(ps.result.BatchWait, plan.BatchWait)
	return ps.publish(plan, a)
}

func planOwner(p Policy, s FleetSnapshot, cooldown time.Duration) (FleetPlan, []OfferCooldown) {
	var cools []OfferCooldown
	for _, g := range s.Pending {
		for _, c := range g.Containers {
			i := slices.IndexFunc(s.Hosts, func(h FleetHost) bool { return c.Host != nil && h.ID == *c.Host && h.State == FleetServing })
			if i < 0 {
				continue
			}
			h := s.Hosts[i]
			missed := OfferCooldown{Region: h.Region, InstanceType: h.InstanceType, Market: h.Market, Until: s.Now.Add(cooldown)}
			misses := !h.Usable.Covers(reservedShape(g.Need)) || !g.Need.runsOn(h.Processor)
			if misses && !slices.ContainsFunc(cools, func(o OfferCooldown) bool { return o == missed }) {
				cools = append(cools, missed)
			}
		}
	}
	s.Offers.Cooldowns = append(slices.Clone(s.Offers.Cooldowns), cools...)
	return PlanFleet(p, s), cools
}

func (ps *fleetPass) cool(owner string, cools []OfferCooldown, why string) {
	for _, c := range cools {
		ps.w.cools = append(ps.w.cools, coolRow{connectionKey: owner, region: c.Region, instanceType: c.InstanceType, market: c.Market, reason: why})
		ps.note("offer cooled", "reason", why, "owner", owner, "region", c.Region, "instance_type", c.InstanceType, "market", c.Market)
	}
}

func (ps *fleetPass) apply(plan FleetPlan, acct account) (map[int]uuid.UUID, error) {
	hosts := map[int]uuid.UUID{}
	for i, a := range plan.Actions {
		if a.Host != nil {
			ps.reasons[uuid.UUID(*a.Host)] = a.Reason
		}
		switch a.Kind {
		case ActionBuy, ActionBuyReserve, ActionRightsize:
			id, err := uuid.NewV7()
			if err != nil {
				return nil, fmt.Errorf("name a host: %w", err)
			}
			ps.w.buys = append(ps.w.buys, requested(id, acct, *a.Offer, a))
			ps.reasons[id] = a.Reason
			hosts[i] = id
		case ActionResume:
			ps.w.resumes = append(ps.w.resumes, uuid.UUID(*a.Host))
			hosts[i] = uuid.UUID(*a.Host)
		case ActionReturnToReserve:
			ps.w.returns = append(ps.w.returns, uuid.UUID(*a.Host))
			if *a.Mode == ReserveHibernate {
				ps.w.hibernate = append(ps.w.hibernate, uuid.UUID(*a.Host))
			}
		case ActionDrain:
			ps.w.drains = append(ps.w.drains, uuid.UUID(*a.Host))
		case ActionHandBack:
			ps.w.handBacks = append(ps.w.handBacks, uuid.UUID(*a.Host))
		case ActionLend:
			ps.w.lends = append(ps.w.lends, uuid.UUID(*a.Host))
		case ActionCancel:
			ps.w.retires = append(ps.w.retires, uuid.UUID(*a.Host))
		case ActionRetireReserve:
			switch Phase(ps.rows[*a.Host].Phase) {
			case PhaseStopped, PhaseRequested:
				ps.w.retires = append(ps.w.retires, uuid.UUID(*a.Host))
			case PhasePreparing:
				ps.w.retirePreparing = append(ps.w.retirePreparing, uuid.UUID(*a.Host))
			case PhaseProvisioning, PhaseBooting, PhaseJoining, PhaseReady, PhaseDraining, PhaseStopping, PhaseResuming,
				PhaseTerminating, PhaseDeleted, PhaseFailed:
			}
		}
	}
	return hosts, nil
}

func requested(id uuid.UUID, acct account, o FleetOffer, a FleetAction) requestedHost {
	h := requestedHost{
		ID: id, Kind: acct.kind(), ConnectionID: acct.connection, CPUMillis: o.Usable.CPUMillis, MemoryBytes: o.Usable.MemoryBytes,
		GPUType: o.Type.GPU, GPUCount: o.Type.GPUCount, Processor: o.Type.Processor, Region: o.Region, AvailabilityZone: o.Zone, AvailabilityZoneID: o.ZoneID,
		InstanceType: o.Type.Name, Market: o.Market, HourlyMicros: o.HourlyMicros, MarginWaived: a.Reason == ReasonSpotWait,
	}
	if !a.Holds.Empty() {
		h.HoldsCPUMillis, h.HoldsMemoryBytes = &a.Holds.CPUMillis, &a.Holds.MemoryBytes
	}
	switch a.Kind {
	case ActionBuyReserve:
		h.ReserveMode, h.HoldsDisks = a.Mode, new(o.Type.DiskSlots())
	case ActionRightsize:
		h.Replaces = new(uuid.UUID(*a.Host))
	case ActionBuy, ActionResume, ActionReturnToReserve, ActionDrain, ActionRetireReserve, ActionCancel, ActionHandBack, ActionLend:
	}
	return h
}

func (ps *fleetPass) settleWaits(plan FleetPlan, bought map[int]uuid.UUID) {
	for _, w := range plan.Waits {
		row := waitRow{}
		if w.Wait != nil {
			row.wait = string(*w.Wait)
		}
		switch {
		case w.Host != nil:
			row.host = uuid.UUID(*w.Host)
		case w.Action != nil:
			id, ok := bought[*w.Action]
			if !ok {
				row = waitRow{}
			}
			row.host = id
		}
		if row.wait == string(WaitLimit) {
			ps.result.Limited++
		}
		if t, ok := ps.traces[w.Container]; ok && t.traceparent != "" && (row.host != t.bought || row.wait != t.wait) && row.wait != "" {
			ps.decisions = append(ps.decisions, capacityDecision{traceparent: t.traceparent, container: w.Container, wait: row})
		}
		ps.waits[w.Container] = row
	}
}

func (ps *fleetPass) carried(a account) map[ReserveMarket]PublishedMarket {
	stored := map[ReserveMarket]PublishedMarket{}
	for _, m := range ps.r.markets {
		plan := m.plan
		if !a.owns(plan.ConnectionID) {
			continue
		}
		stored[ReserveMarket{Preemptible: plan.Preemptible, GPU: plan.GPUType}] = plan
	}
	return stored
}

func sameOwner(a, b *uuid.UUID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func marketKey(a account, m ReserveMarket) string {
	if a.connection == nil {
		return m.String()
	}
	return a.key() + "/" + m.String()
}

func (ps *fleetPass) holds(a account) map[ReserveMarket]MarketHolds {
	holds := map[ReserveMarket]MarketHolds{}
	for m, plan := range ps.carried(a) {
		holds[m] = plan.Holds
	}
	return holds
}

func (ps *fleetPass) publish(plan FleetPlan, a account) error {
	stored := ps.carried(a)
	var last time.Time
	for _, m := range plan.Markets {
		if row, ok := ps.r.markets[marketKey(a, m.Market)]; ok && row.generatedAt.After(last) {
			last = row.generatedAt
		}
	}
	moved := slices.ContainsFunc(plan.Markets, func(mp MarketPlan) bool {
		last := stored[mp.Market]
		return !holdsEqual(last.Holds, mp.Holds) || last.Reason != mp.Reason
	})
	if len(plan.Actions) == 0 && !moved && ps.r.now.Sub(last) < planRefresh {
		return nil
	}
	for _, mp := range plan.Markets {
		key := marketKey(a, mp.Market)
		actions := slices.DeleteFunc(slices.Clone(plan.Actions), func(act FleetAction) bool { return act.Market != mp.Market })
		published := publishedMarket(mp, actions)
		published.ConnectionID = a.connection
		raw, err := json.Marshal(published)
		if err != nil {
			return fmt.Errorf("encode the plan of market %s: %w", key, err)
		}
		if ps.r.markets[key].plan.Decision != published.Decision {
			ps.note("fleet market plan", "market", key, "decision", published.Decision)
		}
		ps.w.markets = append(ps.w.markets, marketRow{Market: key, Plan: raw, GeneratedAt: ps.r.now, ExpiresAt: ps.r.now.Add(planExpiry)})
	}
	return nil
}

func holdsEqual(a, b MarketHolds) bool {
	return a.Running.Load == b.Running.Load && a.Running.At.Equal(b.Running.At) && a.Stopped.Load == b.Stopped.Load && a.Stopped.At.Equal(b.Stopped.At) &&
		a.ShortSince.Equal(b.ShortSince)
}

func (ps *fleetPass) note(msg string, attrs ...any) {
	ps.notes = append(ps.notes, note{msg: msg, attrs: attrs})
}

func (ps *fleetPass) write(ctx context.Context, tx pgx.Tx, q *Queries) error {
	for _, t := range [][2]Phase{
		{PhasePreparing, PhaseTerminating}, {PhaseStopped, PhaseResuming}, {PhaseStopping, PhaseResuming}, {PhaseReady, PhasePreparing},
		{PhaseReady, PhaseDraining}, {PhasePreparing, PhaseReady}, {PhasePreparing, PhaseDraining}, {PhaseStopped, PhaseTerminating},
		{PhaseRequested, PhaseDeleted}, {PhaseReady, PhaseTerminating},
	} {
		if err := transition(t[0], t[1]); err != nil {
			return err
		}
	}
	var wake []string
	moved := false
	if len(ps.w.stuck) > 0 {
		failed, err := q.FailPreparing(ctx, FailPreparingParams{
			Ids: ps.w.stuck, Seconds: preparingLimit.Seconds(),
			Message: fmt.Sprintf("The agent did not prove the host could stop within %s", preparingLimit),
		})
		if err != nil {
			return fmt.Errorf("fail unproven reserves: %w", err)
		}
		for _, id := range failed {
			if _, err := ps.c.containers.StopHostContainers(ctx, tx, HostID(id), "the machine is being replaced"); err != nil {
				return err
			}
			ps.note("reserve failed: its agent never proved it could stop", "host_id", id)
		}
		ps.result.Failed, moved = len(failed), moved || len(failed) > 0
	}
	if len(ps.w.buys) > 0 {
		raw, err := json.Marshal(ps.w.buys)
		if err != nil {
			return fmt.Errorf("encode requested hosts: %w", err)
		}
		if err := q.InsertRequestedHosts(ctx, raw); err != nil {
			return fmt.Errorf("insert requested hosts: %w", err)
		}
		for _, h := range ps.w.buys {
			ps.note("host requested", "host_id", h.ID, "instance_type", h.InstanceType, "market", h.Market, "region", h.Region,
				"zone_id", h.AvailabilityZoneID, "reserve_mode", h.ReserveMode, "reason", ps.reasons[h.ID].Message())
		}
		ps.result.Requested, moved = len(ps.w.buys), true
	}
	if len(ps.w.resumes) > 0 {
		resumed, err := q.ResumeReserves(ctx, ps.w.resumes)
		if err != nil {
			return fmt.Errorf("resume reserves: %w", err)
		}
		ps.result.Resumed, moved = len(resumed), moved || len(resumed) > 0
		for _, id := range resumed {
			ps.note("reserve resuming", "host_id", id, "reason", ps.reasons[id].Message())
		}
	}
	if len(ps.w.returns) > 0 {
		returned, err := q.ReturnToReserve(ctx, ReturnToReserveParams{Ids: ps.w.returns, HibernateIds: ps.w.hibernate})
		if err != nil {
			return fmt.Errorf("return hosts to the reserve: %w", err)
		}
		for _, id := range returned {
			wake = append(wake, id.String())
			ps.note("host returning to the reserve", "host_id", id, "reason", ps.reasons[id].Message())
		}
		if err := ps.evictPacked(ctx, tx, returned); err != nil {
			return err
		}
		ps.result.Returned, moved = len(returned), moved || len(returned) > 0
	}
	for _, d := range []struct {
		ids    []uuid.UUID
		reason string
	}{{ps.w.drains, ReasonIdle.Message()}, {ps.w.unneeded, ReasonUnneeded.Message()}, {ps.w.retirePreparing, ReasonSurplus.Message()}} {
		if len(d.ids) == 0 {
			continue
		}
		drained, err := q.DrainHosts(ctx, DrainHostsParams{Ids: d.ids, Reason: d.reason})
		if err != nil {
			return fmt.Errorf("drain hosts: %w", err)
		}
		for _, id := range drained {
			ps.note("host draining", "host_id", id, "reason", d.reason)
		}
		if err := ps.evictPacked(ctx, tx, drained); err != nil {
			return err
		}
		ps.result.Drained += len(drained)
		moved = moved || len(drained) > 0
	}
	if len(ps.w.unplaced) > 0 {
		ended, err := q.EndUnplacedHosts(ctx, EndUnplacedHostsParams{
			Ids: ps.w.unplaced, Message: fmt.Sprintf("No database container packed onto it was placed on it within %s", ps.c.fleet.DatabasePlaceTimeout),
		})
		if err != nil {
			return fmt.Errorf("end database pool hosts nothing was placed on: %w", err)
		}
		for _, id := range ended {
			ps.note("database pool host ended: nothing packed onto it was placed on it", "host_id", id)
		}
		ps.result.Failed, moved = ps.result.Failed+len(ended), moved || len(ended) > 0
	}
	if len(ps.w.handBacks)+len(ps.w.lends) > 0 {
		changed, err := q.SetHandsBack(ctx, SetHandsBackParams{BackIds: ps.w.handBacks, LendIds: ps.w.lends})
		if err != nil {
			return fmt.Errorf("set hosts handing work back: %w", err)
		}
		for _, id := range changed {
			msg := "host lending to Spot-tolerant work"
			if slices.Contains(ps.w.handBacks, id) {
				msg = "host handing Spot-tolerant work back"
			}
			ps.note(msg, "host_id", id, "reason", ps.reasons[id].Message())
		}
		if err := ps.c.containers.WakeReleasesOnHosts(ctx, tx, changed); err != nil {
			return err
		}
		moved = moved || len(changed) > 0
	}
	if len(ps.w.retires) > 0 {
		retired, err := q.RetireReserves(ctx, ps.w.retires)
		if err != nil {
			return fmt.Errorf("retire reserves: %w", err)
		}
		for _, id := range retired {
			ps.note("reserve retiring", "host_id", id, "reason", ps.reasons[id].Message())
		}
		ps.result.Retired, moved = len(retired), moved || len(retired) > 0
	}
	if err := ps.writeWaits(ctx, q); err != nil {
		return err
	}
	if err := ps.writeSpotRoom(ctx, q); err != nil {
		return err
	}
	for _, c := range ps.w.cools {
		if err := q.InsertCooldown(ctx, InsertCooldownParams{
			ConnectionKey: c.connectionKey, Region: c.region, InstanceType: c.instanceType, Market: string(c.market),
			Seconds: ps.c.fleet.CapacityCooldown.Seconds(), MaxSeconds: (cooldownGrowth * ps.c.fleet.CapacityCooldown).Seconds(), Reason: c.reason,
		}); err != nil {
			return fmt.Errorf("cool offer: %w", err)
		}
	}
	if len(ps.w.markets) > 0 {
		raw, err := json.Marshal(ps.w.markets)
		if err != nil {
			return fmt.Errorf("encode fleet markets: %w", err)
		}
		if err := q.UpsertFleetMarkets(ctx, raw); err != nil {
			return fmt.Errorf("publish fleet markets: %w", err)
		}
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelHost, wake); err != nil {
		return err
	}
	if moved {
		return database.Notify(ctx, tx, ChannelCompute, string(KindPlatform))
	}
	return nil
}

func (ps *fleetPass) evictPacked(ctx context.Context, tx pgx.Tx, hosts []uuid.UUID) error {
	var ids []uuid.UUID
	for _, id := range hosts {
		ids = append(ids, ps.rows[HostID(id)].PackedIds...)
	}
	if len(ids) == 0 {
		return nil
	}
	return ps.c.containers.EvictContainers(ctx, tx, ids)
}

func spotHoldOf(s PoolSpotSeekersRow) spotHold { return spotHold{heldAt: pick.Value(s.SpotHeldAt)} }

func (ps *fleetPass) writeSpotRoom(ctx context.Context, q *Queries) error {
	if len(ps.r.poolSeekers) == 0 {
		return nil
	}
	n := len(ps.r.poolSeekers)
	ids, hosts, heldAt := make([]uuid.UUID, n), make([]uuid.UUID, n), make([]time.Time, n)
	for n, s := range ps.r.poolSeekers {
		host, held := ps.spotRoom[s.ID]
		ids[n], hosts[n] = s.ID, host
		if s.Seeks {
			heldAt[n] = spotHoldOf(s).next(ps.r.now, ps.c.fleet.DatabasePlaceTimeout, held).heldAt
		}
	}
	if err := q.SetSpotHosts(ctx, SetSpotHostsParams{Ids: ids, Hosts: hosts, HeldAt: heldAt}); err != nil {
		return fmt.Errorf("record the Spot hosts that hold room for database nodes on demand: %w", err)
	}
	return nil
}

func (ps *fleetPass) writeWaits(ctx context.Context, q *Queries) error {
	if len(ps.waits) == 0 {
		return nil
	}
	ids := slices.SortedFunc(maps.Keys(ps.waits), func(a, b uuid.UUID) int { return cmp.Compare(a.String(), b.String()) })
	waits, hosts := make([]string, len(ids)), make([]uuid.UUID, len(ids))
	for n, id := range ids {
		waits[n], hosts[n] = ps.waits[id].wait, ps.waits[id].host
	}
	if _, err := q.SetCapacityWaits(ctx, SetCapacityWaitsParams{Ids: ids, Waits: waits, Hosts: hosts}); err != nil {
		return fmt.Errorf("record capacity waits: %w", err)
	}
	return nil
}

func (ps *fleetPass) log(ctx context.Context, logger *slog.Logger) {
	for _, n := range ps.notes {
		logger.InfoContext(ctx, n.msg, n.attrs...)
	}
}
