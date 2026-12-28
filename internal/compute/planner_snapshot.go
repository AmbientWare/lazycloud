package compute

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

type offerRead struct {
	now       time.Time
	hosts     []PlannerHostsRow
	recent    map[string][]RecentShapesRow
	cooldowns []PlannerCooldownsRow
	spot      []SpotQuote
	zoneTypes map[string]map[string][]string
	quotas    map[string][]QuotaRoom
	rates     []billing.ComputeRate
	reported  map[string]int64
}

func readOffers(ctx context.Context, q *Queries, p Policy, now time.Time, cooldown time.Duration) (offerRead, error) {
	r := offerRead{now: now, reported: map[string]int64{}}
	var err error
	if r.hosts, err = q.PlannerHosts(ctx, cooldown.Seconds()); err != nil {
		return r, fmt.Errorf("read fleet hosts: %w", err)
	}
	for _, h := range r.hosts {
		if seen, ok := r.reported[h.InstanceType]; h.SessionEpoch > 0 && h.InstanceType != "" && (!ok || h.MemoryBytes < seen) {
			r.reported[h.InstanceType] = h.MemoryBytes
		}
	}
	recent, err := q.RecentShapes(ctx, recentShapesParams(p))
	if err != nil {
		return r, fmt.Errorf("read recent container shapes: %w", err)
	}
	r.recent = map[string][]RecentShapesRow{}
	for _, row := range recent {
		r.recent[row.Owner] = append(r.recent[row.Owner], row)
	}
	if r.cooldowns, err = q.PlannerCooldowns(ctx); err != nil {
		return r, fmt.Errorf("read cooldowns: %w", err)
	}
	if r.spot, err = readSpotPrices(ctx, q); err != nil {
		return r, err
	}
	if r.quotas, err = quotaRooms(ctx, q, now); err != nil {
		return r, err
	}
	if r.zoneTypes, err = readZoneOfferings(ctx, q); err != nil {
		return r, err
	}
	if r.rates, err = billing.FleetComputeRates(now); err != nil {
		return r, fmt.Errorf("read the fleet's compute rates: %w", err)
	}
	return r, nil
}

func (r offerRead) inputs(fleet Fleet, a account, hosts []FleetHost) OfferInputs {
	zones := map[string]int{}
	for _, h := range hosts {
		if h.State != FleetTerminating && h.ZoneID != "" {
			zones[h.ZoneID]++
		}
	}
	return OfferInputs{
		Now: r.now, Catalog: Catalog(false), Networks: a.networks, Images: fleet.Images, Spot: r.spot, Cooldowns: offerCooldowns(r.cooldowns, a.key()),
		ReportedMemory: r.reported, ZoneHosts: zones, ZoneTypes: r.zoneTypes, StorageRegion: fleet.StorageRegion, Rates: r.rates,
		Quotas: vcpuQuotas(r.quotas[a.key()]), ReadBytes: readsByMarket(r.recent[a.key()]), OwnerPays: a.pays,
	}
}

type fleetRead struct {
	offerRead
	atLossSpent   int64
	pending       []PendingDemandRow
	poolStopped   map[uuid.UUID]time.Time
	poolHeld      map[uuid.UUID][]PoolHostsHeldRow
	poolFailed    map[poolKey]poolFailures
	poolReclaimed map[poolKey]bool
	poolSeekers   []PoolSpotSeekersRow
	markets       map[string]storedMarket
	accounts      []account
	batchWaits    map[string]time.Duration
	unreadable    []error
}

func (c *Compute) readFleet(ctx context.Context, q *Queries, p Policy, now time.Time) (fleetRead, error) {
	r, err := readMarkets(ctx, q, p, now, c.fleet.CapacityCooldown)
	if err != nil {
		return r, err
	}
	if r.accounts, err = c.accounts(ctx, q); err != nil {
		return r, err
	}
	return r, nil
}

func readMarkets(ctx context.Context, q *Queries, p Policy, now time.Time, cooldown time.Duration) (fleetRead, error) {
	offers, err := readOffers(ctx, q, p, now, cooldown)
	if err != nil {
		return fleetRead{}, err
	}
	r := fleetRead{offerRead: offers, markets: map[string]storedMarket{}, batchWaits: map[string]time.Duration{}}
	if r.atLossSpent, err = q.AtLossSpentToday(ctx, billedPhases()); err != nil {
		return r, fmt.Errorf("read today's spend at a loss: %w", err)
	}
	if r.pending, err = q.PendingDemand(ctx, demandBatch); err != nil {
		return r, fmt.Errorf("read pending demand: %w", err)
	}
	stopped, err := q.PoolHostsStopped(ctx)
	if err != nil {
		return r, fmt.Errorf("read when database pool hosts last ran a container: %w", err)
	}
	r.poolStopped = make(map[uuid.UUID]time.Time, len(stopped))
	for _, s := range stopped {
		r.poolStopped[s.HostID] = s.StoppedAt
	}
	held, err := q.PoolHostsHeld(ctx)
	if err != nil {
		return r, fmt.Errorf("read the containers packed onto database pool hosts: %w", err)
	}
	r.poolHeld = map[uuid.UUID][]PoolHostsHeldRow{}
	for _, h := range held {
		r.poolHeld[h.HostID] = append(r.poolHeld[h.HostID], h)
	}
	if r.poolFailed, err = readPoolFailures(ctx, q); err != nil {
		return r, err
	}
	if r.poolReclaimed, err = readSpotReclaims(ctx, q); err != nil {
		return r, err
	}
	if r.poolSeekers, err = q.PoolSpotSeekers(ctx); err != nil {
		return r, fmt.Errorf("read the database nodes on demand that may run on Spot: %w", err)
	}
	waits, err := q.BatchWaits(ctx, BatchWaitsParams{
		SampleSize: demandBatch, QuietSeconds: p.Batch.Quiet.Seconds(), MaxSeconds: p.Batch.Max.Seconds(),
		LookbackSeconds: (p.Batch.Max + p.Batch.Quiet).Seconds(),
	})
	if err != nil {
		return r, fmt.Errorf("read the arrival batches: %w", err)
	}
	for _, w := range waits {
		r.batchWaits[account{connection: w.ConnectionID}.key()] = time.Duration(w.WaitSeconds * float64(time.Second))
	}
	markets, err := q.FleetMarkets(ctx)
	if err != nil {
		return r, fmt.Errorf("read fleet markets: %w", err)
	}
	for _, m := range markets {
		stored := storedMarket{generatedAt: m.GeneratedAt}
		if err := json.Unmarshal(m.Plan, &stored.plan); err != nil {
			r.unreadable = append(r.unreadable, fmt.Errorf("decode the plan of market %s: %w", m.Market, err))
			continue
		}
		r.markets[m.Market] = stored
	}
	return r, nil
}

type storedMarket struct {
	generatedAt time.Time
	plan        PublishedMarket
}

type hostStanding struct {
	Phase, CapacityState, ImageEvidence string
	ReserveMode                         *string
	Connected                           bool
}

func (h PlannerHostsRow) standing(now time.Time) hostStanding {
	return hostStanding{
		Phase: h.Phase, CapacityState: h.CapacityState, ImageEvidence: h.ImageEvidence,
		ReserveMode: h.ReserveMode, Connected: connected(h.State, h.LastSeenAt, now),
	}
}

func fleetStateOf(h hostStanding) FleetState {
	reserve := h.ReserveMode != nil
	switch Phase(h.Phase) {
	case PhaseRequested, PhaseProvisioning, PhaseBooting, PhaseJoining, PhaseResuming:
		if reserve {
			return FleetPreparing
		}
		return FleetStarting
	case PhaseReady:
		if CapacityState(h.CapacityState) != CapacityAvailable {
			return FleetDraining
		}
		if h.Connected {
			return FleetServing
		}
		return FleetUnavailable
	case PhaseDraining:
		return FleetDraining
	case PhasePreparing:
		return FleetPreparing
	case PhaseStopping:
		return FleetStopping
	case PhaseStopped:
		if reserve && ReserveMode(*h.ReserveMode) == ReserveHibernate {
			switch ImageEvidence(h.ImageEvidence) {
			case EvidenceSaved:
				return FleetImageSaved
			case EvidenceUnknown:
				return FleetHibernateUnverified
			case EvidenceFailed, EvidenceUnavailable:
			}
		}
		return FleetStopped
	case PhaseTerminating, PhaseDeleted, PhaseFailed:
		return FleetTerminating
	}
	return FleetUnavailable
}

func fleetHostOf(h PlannerHostsRow, now time.Time) FleetHost {
	market := marketOf(h.Market)
	moves := make([]Requirement, len(h.MoveCpu))
	for n := range moves {
		moves[n] = Requirement{Region: h.MoveRegion[n], Preemptible: true, GPUCount: int(h.MoveGpuCount[n]),
			CPUMillis: cpu.Millis(h.MoveCpu[n]), MemoryBytes: h.MoveMemory[n]}
		if h.MoveGpus[n] != "" {
			moves[n].GPUs = strings.Split(h.MoveGpus[n], ",")
		}
	}
	return FleetHost{
		ID: HostID(h.ID), InstanceType: h.InstanceType, Region: h.Region, Zone: h.AvailabilityZone, ZoneID: h.AvailabilityZoneID,
		Market: market, GPU: h.GpuType, Processor: cpu.Processor(h.Processor), State: fleetStateOf(h.standing(now)),
		Usable:     FleetCapacity{CPUMillis: h.CpuMillis, MemoryBytes: h.MemoryBytes, GPUs: int(h.GpuCount)},
		Load:       FleetCapacity{CPUMillis: cpu.Millis(h.UsedCpu), MemoryBytes: h.UsedMemory, GPUs: int(h.UsedGpus)},
		Containers: int(h.Containers), UsedDisks: int(h.UsedDisks), Protected: h.InterruptionAt != nil,
		Requested:             Phase(h.Phase) == PhaseRequested,
		ReserveMode:           (*ReserveMode)(h.ReserveMode),
		HibernationConfigured: h.HibernationConfigured,
		Stoppable:             ec2CanStop(h, market) && !agentRefusedStop(h),
		HourlyMicros:          h.HourlyMicros, PhaseAt: h.PhaseAt,
		StartRefused: h.StartRefused, Replaces: (*HostID)(h.Replaces), Slept: h.PreparedAgentVersion != nil, RightsizeRefusedAt: h.RightsizeRefusedAt,
		HandsBack: h.HandsBackAt != nil, Moves: moves, Stays: h.Stays, StoppedAt: h.StoppedAt,
		Packed: FleetCapacity{CPUMillis: cpu.Millis(h.PackedCpu), MemoryBytes: h.PackedMemory},
	}
}

func ec2CanStop(h PlannerHostsRow, market Market) bool {
	onPersistentSpotRequest := h.SpotRequestID != nil
	return market == MarketOnDemand || onPersistentSpotRequest
}

func agentRefusedStop(h PlannerHostsRow) bool {
	return Phase(h.Phase) == PhaseReady && h.ReserveMode != nil
}

func stuckPreparing(h PlannerHostsRow, now time.Time) bool {
	return Phase(h.Phase) == PhasePreparing && now.Sub(h.PhaseAt) >= preparingLimit &&
		(h.UpdatingUntil == nil || !h.UpdatingUntil.After(now))
}

type pendingGroup struct {
	connection *uuid.UUID
	group      DemandGroup
}

func pendingGroups(rows []PendingDemandRow) ([]pendingGroup, []databaseDemand, error) {
	var out []pendingGroup
	var databases []databaseDemand
	for _, r := range rows {
		if r.Database {
			for n, id := range r.Ids {
				d := databaseDemand{
					connection: r.ConnectionID, container: id, size: r.DatabaseSize, since: r.Created[n],
					region: r.Region, at: databasePlace{region: r.DatabaseRegion, zone: r.DatabaseZone, avoidZone: r.DatabaseAvoidZone},
					spot: r.Preemptible, volume: poolVolume{held: r.Volumes[n], attached: r.Attached[n]},
				}
				if r.Bought[n] != uuid.Nil {
					d.bought = &r.Bought[n]
				}
				if r.RanOn[n] != uuid.Nil {
					d.ranOn = &r.RanOn[n]
				}
				databases = append(databases, d)
			}
			continue
		}
		if r.Machine != "" {
			continue
		}
		var gpus []string
		if err := json.Unmarshal(r.Gpus, &gpus); err != nil {
			return nil, nil, fmt.Errorf("decode the GPUs pending containers ask for: %w", err)
		}
		g := pendingGroup{connection: r.ConnectionID, group: DemandGroup{Need: Requirement{
			Region: r.Region, Zone: r.Zone, Processor: cpu.Processor(r.Processor), Preemptible: r.Preemptible, GPUs: gpus, GPUCount: int(r.GpuCount),
			CPUMillis: cpu.Millis(r.CpuMillis), MemoryBytes: r.MemoryBytes, Disks: int(r.Disks),
			Read: VolumeReadOf(r.ReadRegion, r.ReadBytes), Packs: r.Packs,
		}}}
		for n, id := range r.Ids {
			c := PendingContainer{ID: id, Since: r.Created[n]}
			if r.Bought[n] != uuid.Nil {
				c.Host = new(HostID(r.Bought[n]))
			}
			g.group.Containers = append(g.group.Containers, c)
		}
		out = append(out, g)
	}
	return out, databases, nil
}

func recentShapesParams(p Policy) RecentShapesParams {
	return RecentShapesParams{
		WindowSeconds: p.LargestShape.Window.Seconds(), SampleSize: demandBatch, ArrivalSeconds: p.ArrivalWindow.Seconds(), WarmSeconds: p.WarmWindow.Seconds(),
		BatchQuietSeconds: p.Batch.Quiet.Seconds(), BatchMaxSeconds: p.Batch.Max.Seconds(),
	}
}

func (r RecentShapesRow) market() (ReserveMarket, bool) {
	switch {
	case r.GpuType != "":
		return ReserveMarket{Preemptible: r.Preemptible, GPU: r.GpuType}, true
	case r.Gpus > 0:
		return ReserveMarket{}, false
	}
	return ReserveMarket{Preemptible: r.Preemptible}, true
}

func readsByMarket(rows []RecentShapesRow) map[ReserveMarket]int64 {
	reads := map[ReserveMarket]int64{}
	for _, r := range rows {
		if m, ok := r.market(); ok && shapeKind(r.Kind) == shapeRecent && r.ReadBytes > 0 && r.Starts > 0 {
			reads[m] = r.ReadBytes / int64(r.Starts)
		}
	}
	return reads
}

type shapeKind string

const (
	shapeRecent  shapeKind = "recent"
	shapeStarted shapeKind = "started"
	shapeBurst   shapeKind = "burst"
	shapeArrived shapeKind = "arrived"
)

func shapesByMarket(rows []RecentShapesRow) (recent, started, burst, arrived map[ReserveMarket]FleetCapacity, disks map[ReserveMarket]int) {
	recent, started, burst, arrived = map[ReserveMarket]FleetCapacity{}, map[ReserveMarket]FleetCapacity{}, map[ReserveMarket]FleetCapacity{}, map[ReserveMarket]FleetCapacity{}
	disks = map[ReserveMarket]int{}
	for _, r := range rows {
		m, ok := r.market()
		if !ok {
			continue
		}
		shape := FleetCapacity{CPUMillis: cpu.Millis(r.CpuMillis), MemoryBytes: r.MemoryBytes, GPUs: int(r.Gpus)}
		switch shapeKind(r.Kind) {
		case shapeRecent:
			recent[m], disks[m] = recent[m].Upper(shape), max(disks[m], int(r.Disks))
		case shapeStarted:
			started[m] = started[m].Upper(shape)
		case shapeBurst:
			burst[m] = burst[m].Upper(shape)
		case shapeArrived:
			arrived[m] = arrived[m].Plus(shape)
		}
	}
	return recent, started, burst, arrived, disks
}

func offerCooldowns(rows []PlannerCooldownsRow, owner string) []OfferCooldown {
	var out []OfferCooldown
	for _, r := range rows {
		if r.ConnectionKey != owner && r.AvailabilityZoneID == "" {
			continue
		}
		out = append(out, OfferCooldown{Region: r.Region, ZoneID: r.AvailabilityZoneID, InstanceType: r.InstanceType, Market: Market(r.Market), Until: r.Until})
	}
	return out
}

func vcpuQuotas(rooms []QuotaRoom) []VCPUQuota {
	var out []VCPUQuota
	for _, r := range rooms {
		if r.Known {
			out = append(out, VCPUQuota{Key: QuotaKey{Region: r.Region, Class: r.Class, Market: r.Market}, VCPUs: r.VCPUs})
		}
	}
	return out
}
