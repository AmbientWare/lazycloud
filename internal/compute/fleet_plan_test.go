package compute

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/billing"
)

var (
	planSmall = CatalogType{Name: "m.small", Topology: twoPerCore(16), MemoryBytes: 16 * gib, prices: [4]int64{100_000, 100_000, 100_000, 100_000}}
	planLarge = CatalogType{Name: "m.large", Topology: twoPerCore(64), MemoryBytes: 64 * gib, prices: [4]int64{300_000, 300_000, 300_000, 300_000}}
	small     = planSmall.Usable(0)
	large     = planLarge.Usable(0)
	onDemand  = ReserveMarket{}
)

func planPolicy(warm, stopped FleetCapacity) Policy {
	p := DefaultPolicy()
	p.Provision, p.CostHorizon, p.Keep = 5*time.Minute, time.Hour, 2*time.Minute
	p.Spot = MarketReserve{}
	p.OnDemand = MarketReserve{Warm: HeadroomTarget{Floor: warm}, Stopped: HeadroomTarget{Floor: stopped}}
	p.GPU = nil
	return p
}

func planSnapshot(t *testing.T, hosts ...FleetHost) FleetSnapshot {
	in := offerInputs(t)
	in.Catalog, in.OwnerPays = []CatalogType{planSmall, planLarge}, true
	return FleetSnapshot{Now: offerNow, Hosts: hosts, Offers: in, HostRoom: 100, ReserveRoom: 100}
}

func planHost(id byte, typ CatalogType, state FleetState) FleetHost {
	price, _ := typ.OnDemandMicros("us-east-2")
	h := FleetHost{
		ID: HostID{id}, InstanceType: typ.Name, Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1",
		Market: MarketOnDemand, Usable: typ.Usable(0), State: state, Stoppable: true,
		HourlyMicros: new(price + rootDiskMicros("us-east-2", rootVolumeGiB, baselineMiBps) + 5000),
	}
	if h.reserve() {
		h.ReserveMode = new(ReserveStop)
	}
	return h
}

func idle(h FleetHost) FleetHost {
	h.PhaseAt = offerNow.Add(-time.Hour)
	return h
}

func marketPlan(t *testing.T, plan FleetPlan, m ReserveMarket) MarketPlan {
	t.Helper()
	for _, mp := range plan.Markets {
		if mp.Market == m {
			return mp
		}
	}
	t.Fatalf("no plan for %s", m)
	return MarketPlan{}
}

func actionsOf(plan FleetPlan, kinds ...FleetActionKind) []FleetAction {
	var out []FleetAction
	for _, a := range plan.Actions {
		if slices.Contains(kinds, a.Kind) {
			out = append(out, a)
		}
	}
	return out
}

func boughtTypes(plan FleetPlan) []string {
	var names []string
	for _, a := range actionsOf(plan, ActionBuy) {
		names = append(names, a.Offer.Type.Name)
	}
	return names
}

func boughtForWork(plan FleetPlan) []string {
	var names []string
	for _, a := range actionsOf(plan, ActionBuy) {
		if len(a.Containers) > 0 {
			names = append(names, a.Offer.Type.Name)
		}
	}
	return names
}

func hostsOf(actions []FleetAction) []HostID {
	var ids []HostID
	for _, a := range actions {
		ids = append(ids, *a.Host)
	}
	return ids
}

func TestPlanBuysTheLowerTotalCostForTheWarmTarget(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		target FleetCapacity
		want   []string
	}{
		{small, []string{"m.small"}},
		{small.Times(4), []string{"m.large"}},
		{large.Times(4), []string{"m.large", "m.large", "m.large", "m.large"}},
	} {
		plan := PlanFleet(planPolicy(c.target, FleetCapacity{}), planSnapshot(t))
		if got := boughtTypes(plan); !slices.Equal(got, c.want) {
			t.Errorf("target %+v bought %v", c.target, got)
		}
		if mp := marketPlan(t, plan, onDemand); !mp.Shortfall.Empty() {
			t.Errorf("target %+v left %+v short", c.target, mp.Shortfall)
		}
	}
	t.Run("a GPU market's share is whole cards", func(t *testing.T) {
		typ := mustType(t, "g6.xlarge")
		busy := func(id byte, state FleetState) FleetHost {
			h := planHost(id, typ, state)
			h.Market, h.GPU, h.Containers = MarketSpot, "L4", 1
			h.Load = FleetCapacity{CPUMillis: 1000, MemoryBytes: 8 * gib, GPUs: 1}
			return h
		}
		snapshot := func(hosts ...FleetHost) FleetSnapshot {
			s := spotQuoted(planSnapshot(t, hosts...), 300_000, "g6.xlarge", "g6.2xlarge")
			s.Offers.Catalog = FleetCatalog()
			return s
		}
		for _, state := range []FleetState{FleetServing, FleetStarting} {
			if got := actionsOf(PlanFleet(gpuPolicy(), snapshot(busy(1, state))), ActionBuy); len(got) > 0 {
				t.Fatalf("one job on a %s host: bought %+v, want no warm card", state, got)
			}
		}
		got := actionsOf(PlanFleet(gpuPolicy(), snapshot(busy(1, FleetServing), busy(2, FleetServing), busy(3, FleetServing), busy(4, FleetServing))), ActionBuy)
		if len(got) != 1 || got[0].Offer.Usable.GPUs != 1 || got[0].Offer.Market != MarketSpot {
			t.Fatalf("four jobs: bought %+v, want one Spot warm card", got)
		}
	})
}

func TestPlanRetiresAPendingReserveBeforeTheReadyOneItWouldReplace(t *testing.T) {
	t.Parallel()
	ready := planHost(1, planSmall, FleetStopped)
	pending := planHost(2, planSmall, FleetPreparing)
	plan := PlanFleet(planPolicy(FleetCapacity{}, small), planSnapshot(t, ready, pending))
	mp := marketPlan(t, plan, onDemand)
	if got := hostsOf(actionsOf(plan, ActionRetireReserve)); !slices.Equal(got, []HostID{{2}}) || mp.ReserveReady != small {
		t.Fatalf("retired %v ready %+v", got, mp.ReserveReady)
	}
	t.Run("an interrupted reserve is retired and replaced", func(t *testing.T) {
		interrupted := planHost(1, planSmall, FleetStopped)
		interrupted.Protected = true
		plan := PlanFleet(planPolicy(FleetCapacity{}, small), planSnapshot(t, interrupted))
		if got := hostsOf(actionsOf(plan, ActionRetireReserve)); !slices.Equal(got, []HostID{{1}}) || len(actionsOf(plan, ActionBuyReserve)) != 1 {
			t.Fatalf("actions %+v", plan.Actions)
		}
	})
	t.Run("a resume in the same pass keeps the last ready reserve", func(t *testing.T) {
		cheap := planHost(1, planSmall, FleetStopped)
		cheap.HourlyMicros = new(int64(10))
		preparing := planHost(2, planSmall, FleetPreparing)
		keep := planHost(3, planSmall, FleetStopped)
		keep.HourlyMicros = new(int64(20))
		plan := PlanFleet(planPolicy(small, small), planSnapshot(t, cheap, preparing, keep))
		mp := marketPlan(t, plan, onDemand)
		if got := hostsOf(actionsOf(plan, ActionResume)); !slices.Equal(got, []HostID{{1}}) {
			t.Fatalf("resumed %v", got)
		}
		if retired := hostsOf(actionsOf(plan, ActionRetireReserve)); slices.Contains(retired, HostID{3}) || mp.ReserveReady != small {
			t.Fatalf("retired %v ready %+v", retired, mp.ReserveReady)
		}
	})
	t.Run("reserves are bought only within the host limit", func(t *testing.T) {
		for _, room := range []int{0, 100} {
			s := planSnapshot(t)
			s.HostRoom = room
			plan := PlanFleet(planPolicy(FleetCapacity{}, small.Times(2)), s)
			if n := len(actionsOf(plan, ActionBuyReserve)); (n > 0) != (room > 0) {
				t.Errorf("host room %d: %d reserves bought", room, n)
			}
		}
	})
	t.Run("a Spot GPU reserve that serves is awaited", func(t *testing.T) {
		for _, gpu := range []bool{true, false} {
			h := planHost(1, mustType(t, "c6a.4xlarge"), FleetServing)
			m := ReserveMarket{Preemptible: true}
			if gpu {
				h = planHost(1, mustType(t, "g6.4xlarge"), FleetServing)
				h.GPU, m.GPU = "L4", "L4"
			}
			h.Market, h.Load, h.Containers, h.PhaseAt = MarketSpot, FleetCapacity{CPUMillis: 1000, MemoryBytes: gib, GPUs: h.Usable.GPUs}, 1, offerNow.Add(-time.Hour)
			s := gpuPlanSnapshot(t, h)
			s.Offers.Spot = append(s.Offers.Spot, SpotQuote{Region: "us-east-2", ZoneID: "use2-az1", InstanceType: "c6a.4xlarge", HourlyMicros: 200_000, ObservedAt: offerNow})
			p := gpuPolicy()
			p.Spot = MarketReserve{Stopped: HeadroomTarget{Floor: cpuGiB(3000, 12)}}
			var bought []FleetAction
			for _, a := range actionsOf(PlanFleet(p, s), ActionBuyReserve) {
				if a.Market == m {
					bought = append(bought, a)
				}
			}
			if (len(bought) == 0) != gpu {
				t.Errorf("%s bought reserves %+v while its host serves", m, bought)
			}
		}
	})
	t.Run("a GPU reserve stays within the size cap", func(t *testing.T) {
		spotL4 := ReserveMarket{Preemptible: true, GPU: "L4"}
		s := spotQuoted(spotQuoted(planSnapshot(t), 300_000, "g6.xlarge", "g6.2xlarge", "g6.4xlarge"), 50_000, "g6.8xlarge", "g6.12xlarge", "g6.16xlarge", "g6.48xlarge")
		s.Offers.Catalog = FleetCatalog()
		s.Offers.Cooldowns = cooling("g6.xlarge", "g6.2xlarge", "g6.4xlarge")
		plan := PlanFleet(gpuPolicy(), s)
		for _, a := range actionsOf(plan, ActionBuyReserve) {
			if a.Market == spotL4 {
				t.Errorf("bought reserve %s", a.Offer.Key())
			}
		}
		if mp := marketPlan(t, plan, spotL4); mp.Reason != WaitCooldown {
			t.Errorf("the Spot L4 market's reason %q, want %q", mp.Reason, WaitCooldown)
		}
	})
	t.Run("reserves for a load peak stay for the cost horizon", func(t *testing.T) {
		p := planPolicy(FleetCapacity{}, FleetCapacity{})
		p.OnDemand.Stopped.LoadPercent = 50
		woken := idle(planHost(3, planSmall, FleetServing))
		woken.Slept = true
		for _, c := range []struct {
			ago   time.Duration
			keeps bool
		}{{p.CostHorizon / 2, true}, {p.CostHorizon, false}} {
			s := planSnapshot(t, planHost(1, planSmall, FleetStopped), planHost(2, planSmall, FleetStopped), woken)
			s.Holds = map[ReserveMarket]MarketHolds{onDemand: {Stopped: LoadPeak{Load: small.Times(3), At: offerNow.Add(-c.ago)}}}
			plan := PlanFleet(p, s)
			retired, returned := actionsOf(plan, ActionRetireReserve), actionsOf(plan, ActionReturnToReserve)
			if c.keeps && (len(retired) > 0 || len(returned) != 1) || !c.keeps && (len(retired) != 2 || len(actionsOf(plan, ActionDrain)) != 1) {
				t.Errorf("peak %s ago: actions %+v", c.ago, plan.Actions)
			}
		}
	})
}

func TestOnDemandHostsHandSpotWorkBackWhileSpotCanHostIt(t *testing.T) {
	t.Parallel()
	quoted := func(s FleetSnapshot) FleetSnapshot {
		s.Offers.Spot = append(s.Offers.Spot, SpotQuote{Region: "us-east-2", ZoneID: "use2-az1", InstanceType: planSmall.Name, HourlyMicros: 30_000, ObservedAt: offerNow})
		return s
	}
	moves := []Requirement{{Preemptible: true, CPUMillis: 2000, MemoryBytes: 2 * gib}}
	moving := planHost(1, planSmall, FleetServing)
	moving.Load, moving.Moves, moving.Containers = cpuGiB(2000, 2), moves, 1
	kept := planHost(2, planSmall, FleetServing)
	kept.Load, kept.Moves, kept.Stays, kept.Containers = cpuGiB(4000, 4), moves, true, 2
	empty := planHost(3, planSmall, FleetServing)
	p := planPolicy(FleetCapacity{}, FleetCapacity{})

	s := quoted(planSnapshot(t, moving, kept, empty))
	need, waiting := pendingOne(Requirement{Preemptible: true, CPUMillis: 1000, MemoryBytes: gib}, nil)
	s.Pending = []DemandGroup{need}
	plan := PlanFleet(p, s)
	if back := actionsOf(plan, ActionHandBack); !slices.Equal(hostsOf(back), []HostID{moving.ID}) || len(actionsOf(plan, ActionLend)) > 0 {
		t.Fatalf("with Spot quoted: %+v", plan.Actions)
	}
	if w := waitOf(t, plan, waiting); w.Wait != nil {
		t.Fatalf("Spot-tolerant work waits %+v, want the room the kept host lends", w)
	}

	cooling := quoted(planSnapshot(t, moving))
	cooling.Offers.Cooldowns = []OfferCooldown{{Region: "us-east-2", ZoneID: "use2-az2", InstanceType: planLarge.Name, Market: MarketSpot, Until: offerNow.Add(time.Minute)}}
	if plan := PlanFleet(p, cooling); len(actionsOf(plan, ActionHandBack)) > 0 {
		t.Fatalf("while a Spot pool of the region cools: %+v", plan.Actions)
	}

	moving.HandsBack = true
	if plan := PlanFleet(p, cooling); len(plan.Actions) > 0 {
		t.Fatalf("handing back while Spot still hosts the work: %+v", plan.Actions)
	}
	if plan := PlanFleet(p, planSnapshot(t, moving, kept)); !slices.Equal(hostsOf(actionsOf(plan, ActionLend)), []HostID{moving.ID}) {
		t.Fatalf("once no Spot offer is left: %+v", plan.Actions)
	}
	kept.HandsBack = true
	if plan := PlanFleet(p, quoted(planSnapshot(t, kept))); !slices.Equal(hostsOf(actionsOf(plan, ActionLend)), []HostID{kept.ID}) {
		t.Fatalf("a host handing back that runs work that cannot move: %+v", plan.Actions)
	}
	t.Run("a reserve is lent only above the stopped target", func(t *testing.T) {
		for _, c := range []struct {
			reserves int
			target   FleetCapacity
			borrows  bool
		}{
			{1, small, false},
			{3, small.Times(3), false},
			{3, small.Times(2), true},
		} {
			var hosts []FleetHost
			for i := range c.reserves {
				hosts = append(hosts, planHost(byte(i+1), planSmall, FleetStopped))
			}
			s := planSnapshot(t, hosts...)
			s.Pending = []DemandGroup{{Need: Requirement{Preemptible: true, CPUMillis: 4000, MemoryBytes: 4 * gib}, Containers: []PendingContainer{{ID: uuid.New(), Since: offerNow}}}}
			plan := PlanFleet(planPolicy(FleetCapacity{}, c.target), s)
			if borrowed := len(actionsOf(plan, ActionResume)) == 1; borrowed != c.borrows {
				t.Errorf("%d reserves, target %+v: actions %+v", c.reserves, c.target, plan.Actions)
			}
		}
	})
}

func pendingOne(need Requirement, host *HostID) (DemandGroup, uuid.UUID) {
	id := uuid.New()
	return DemandGroup{Need: need, Containers: []PendingContainer{{ID: id, Since: offerNow, Host: host}}}, id
}

func waitOf(t *testing.T, plan FleetPlan, id uuid.UUID) ContainerWait {
	t.Helper()
	for _, w := range plan.Waits {
		if w.Container == id {
			return w
		}
	}
	t.Fatalf("no wait for %s", id)
	return ContainerWait{}
}

func TestPlanPlacesDemandOnReadyRoomThenStartingHostsThenReservesThenPurchases(t *testing.T) {
	t.Parallel()
	need := Requirement{CPUMillis: 4000, MemoryBytes: 4 * gib}
	p := planPolicy(FleetCapacity{}, FleetCapacity{})

	s := planSnapshot(t, planHost(1, planSmall, FleetServing))
	g, id := pendingOne(need, nil)
	s.Pending = []DemandGroup{g}
	if plan := PlanFleet(p, s); len(plan.Actions) > 0 || waitOf(t, plan, id).Wait != nil {
		t.Fatalf("ready room: %+v %+v", plan.Actions, waitOf(t, plan, id))
	}

	s = planSnapshot(t, planHost(1, planSmall, FleetStarting), planHost(2, planSmall, FleetStarting))
	g, id = pendingOne(need, new(HostID{2}))
	s.Pending = []DemandGroup{g}
	if w := waitOf(t, PlanFleet(p, s), id); *w.Wait != WaitProvisioning || *w.Host != (HostID{2}) {
		t.Fatalf("the host bought for it: %+v", w)
	}

	s = planSnapshot(t, planHost(1, planSmall, FleetStopped))
	g, id = pendingOne(need, nil)
	s.Pending = []DemandGroup{g}
	plan := PlanFleet(p, s)
	if w := waitOf(t, plan, id); len(plan.Actions) != 1 || plan.Actions[0].Kind != ActionResume ||
		!slices.Equal(plan.Actions[0].Containers, []uuid.UUID{id}) || *w.Host != (HostID{1}) {
		t.Fatalf("reserve: %+v %+v", plan.Actions, w)
	}

	s = planSnapshot(t)
	g, id = pendingOne(need, nil)
	s.Pending = []DemandGroup{g}
	plan = PlanFleet(p, s)
	if w := waitOf(t, plan, id); len(plan.Actions) != 1 || plan.Actions[0].Kind != ActionBuy || *w.Wait != WaitProvisioning || *w.Action != 0 {
		t.Fatalf("purchase: %+v %+v", plan.Actions, w)
	}

	s.HostRoom = 0
	plan = PlanFleet(p, s)
	if w := waitOf(t, plan, id); len(plan.Actions) > 0 || *w.Wait != WaitLimit || marketPlan(t, plan, onDemand).Reason != WaitLimit {
		t.Fatalf("fleet limit: %+v %+v", plan.Actions, w)
	}
	t.Run("GPU work resumes the reserve of its market", func(t *testing.T) {
		for _, c := range []struct {
			preemptible bool
			want        HostID
		}{{true, HostID{1}}, {false, HostID{2}}} {
			s := gpuPlanSnapshot(t, gpuReserve(t, 1, MarketSpot), gpuReserve(t, 2, MarketOnDemand))
			s.Pending = []DemandGroup{{Need: Requirement{Preemptible: c.preemptible, GPUs: []string{"L4"}, GPUCount: 1, CPUMillis: 1000, MemoryBytes: 4 * gib},
				Containers: []PendingContainer{{ID: uuid.New(), Since: offerNow}}}}
			plan := PlanFleet(gpuPolicy(), s)
			if got := hostsOf(actionsOf(plan, ActionResume)); !slices.Equal(got, []HostID{c.want}) || len(boughtForWork(plan)) > 0 {
				t.Errorf("preemptible %t: resumed %v, bought %v", c.preemptible, got, boughtForWork(plan))
			}
		}
	})
	t.Run("packing CPU work takes a GPU host's room", func(t *testing.T) {
		h := planHost(1, mustType(t, "g6.4xlarge"), FleetServing)
		h.Market, h.GPU = MarketSpot, "L4"
		h.Load, h.Containers = FleetCapacity{CPUMillis: 2000, MemoryBytes: 13 * gib, GPUs: 1}, 1
		for _, packs := range []bool{true, false} {
			s := spotQuoted(gpuPlanSnapshot(t, h), 100_000, "c6a.xlarge", "c6a.2xlarge")
			g, id := pendingOne(Requirement{Preemptible: true, Packs: packs, CPUMillis: 4000, MemoryBytes: 8 * gib}, nil)
			s.Pending = []DemandGroup{g}
			plan := PlanFleet(gpuPolicy(), s)
			if bought := boughtForWork(plan); (len(bought) == 0) != packs || packs && waitOf(t, plan, id).Wait != nil {
				t.Errorf("packs %t: bought %v, wait %+v", packs, bought, waitOf(t, plan, id))
			}
		}
	})
	t.Run("a stopping reserve is resumed only when it serves sooner", func(t *testing.T) {
		p := gpuPolicy()
		p.Starts = StartTimes{
			Launch: 23 * time.Second, GPULaunch: 150 * time.Second, Resume: 15 * time.Second, GPUResume: 70 * time.Second,
			SpotDisable: 66 * time.Second, SpotDisableMax: 180 * time.Second,
		}
		cpuSpot := Requirement{Preemptible: true, CPUMillis: 4000, MemoryBytes: 8 * gib}
		for _, c := range []struct {
			name    string
			gpu     bool
			state   FleetState
			stopped time.Duration
			resumes bool
		}{
			{"L4, request active", true, FleetStopping, 33 * time.Second, true},
			{"CPU, request active", false, FleetStopping, 33 * time.Second, false},
			{"L4, request active past the bound", true, FleetStopping, p.Starts.SpotDisableMax + time.Second, false},
		} {
			h := planHost(1, planSmall, c.state)
			need := cpuSpot
			if c.gpu {
				h = gpuReserve(t, 1, MarketSpot)
				h.State, need = c.state, l4Job
			}
			h.Market, h.StoppedAt = MarketSpot, new(offerNow.Add(-c.stopped))
			s := spotQuoted(gpuPlanSnapshot(t, h), 200_000, "m.small")
			s.Offers.Catalog = append(s.Offers.Catalog, planSmall)
			g, _ := pendingOne(need, nil)
			s.Pending = []DemandGroup{g}
			plan := PlanFleet(p, s)
			resumed := slices.Equal(hostsOf(actionsOf(plan, ActionResume)), []HostID{h.ID})
			if resumed != c.resumes || resumed == (len(boughtForWork(plan)) == 1) {
				t.Errorf("%s: resumed %t, bought %v; want a resume %t", c.name, resumed, boughtForWork(plan), c.resumes)
			}
		}
	})
}

var (
	planFast  = CatalogType{Name: "fast", Topology: twoPerCore(16), MemoryBytes: 16 * gib, Hibernates: true, prices: [4]int64{100_000, 100_000, 100_000, 100_000}}
	planRoomy = CatalogType{Name: "roomy", Topology: twoPerCore(16), MemoryBytes: 64 * gib, Hibernates: true, prices: [4]int64{200_000, 200_000, 200_000, 200_000}}
)

func TestPlanWarmFloorConvergesOnTheCheapestHost(t *testing.T) {
	t.Parallel()
	p := planPolicy(small, FleetCapacity{})
	snapshot := func(hosts ...FleetHost) FleetSnapshot { return planSnapshot(t, hosts...) }
	big := idle(planHost(1, planLarge, FleetServing))
	plan := PlanFleet(p, snapshot(big))
	if moves := actionsOf(plan, ActionRightsize); len(plan.Actions) != 1 || len(moves) != 1 || *moves[0].Host != big.ID ||
		moves[0].Offer.Type.Name != planSmall.Name {
		t.Fatalf("idle %s: %+v", planLarge.Name, plan.Actions)
	}
	if plan := PlanFleet(p, snapshot(big, planHost(2, planSmall, FleetStarting))); len(plan.Actions) > 0 {
		t.Fatalf("while the replacement starts: %+v", plan.Actions)
	}
	plan = PlanFleet(p, snapshot(big, idle(planHost(2, planSmall, FleetServing))))
	if got := hostsOf(plan.Actions); !slices.Equal(got, []HostID{{1}}) || plan.Actions[0].Kind != ActionDrain {
		t.Fatalf("once it serves: %+v", plan.Actions)
	}
	busy := planHost(1, planLarge, FleetServing)
	busy.Load, busy.Containers = cpuGiB(1000, 1), 1
	if plan := PlanFleet(p, snapshot(busy)); len(plan.Actions) > 0 {
		t.Fatalf("a serving host was replaced: %+v", plan.Actions)
	}
	refused := big
	refused.RightsizeRefusedAt = new(offerNow.Add(-p.CostHorizon + time.Minute))
	if plan := PlanFleet(p, snapshot(refused)); len(plan.Actions) > 0 {
		t.Fatalf("a host whose replacement EC2 refused within the cost horizon: %+v", plan.Actions)
	}
	replacement := idle(planHost(2, planSmall, FleetServing))
	replacement.Replaces = new(busy.ID)
	if plan := PlanFleet(p, snapshot(busy, replacement)); len(plan.Actions) > 0 {
		t.Fatalf("while the replaced host works: %+v", plan.Actions)
	}
	done := idle(planHost(1, planLarge, FleetServing))
	plan = PlanFleet(p, snapshot(done, replacement))
	if got := hostsOf(plan.Actions); !slices.Equal(got, []HostID{{1}}) || plan.Actions[0].Kind != ActionDrain {
		t.Fatalf("once its work ends: %+v", plan.Actions)
	}
	t.Run("a resumed reserve returns once a cheaper host takes its slot", func(t *testing.T) {
		big := mustType(t, "c6a.8xlarge")
		p := planPolicy(cpuGiB(2000, 4), big.Usable(0))
		snapshot := func(readyFor time.Duration, hosts ...FleetHost) FleetSnapshot {
			resumed := planHost(1, big, FleetServing)
			resumed.PhaseAt, resumed.Slept = offerNow.Add(-readyFor), true
			s := planSnapshot(t, append([]FleetHost{resumed}, hosts...)...)
			s.Offers.Catalog = FleetCatalog()
			s.Holds = map[ReserveMarket]MarketHolds{onDemand: {Running: LoadPeak{Load: cpuGiB(2000, 4), At: offerNow.Add(-readyFor)}}}
			return s
		}
		plan := PlanFleet(p, snapshot(p.Keep/2))
		if mp := marketPlan(t, plan, onDemand); mp.Reason != WaitReturning || len(plan.Actions) > 0 {
			t.Fatalf("within the keep window: reason %q, actions %+v", mp.Reason, plan.Actions)
		}
		plan = PlanFleet(p, snapshot(p.Keep+time.Minute))
		moves := actionsOf(plan, ActionRightsize)
		if len(moves) != 1 || *moves[0].Host != (HostID{1}) || len(actionsOf(plan, ActionBuyReserve)) > 0 {
			t.Fatalf("steady: %+v", plan.Actions)
		}
		replacement := idle(planHost(2, moves[0].Offer.Type, FleetServing))
		plan = PlanFleet(p, snapshot(p.Keep+time.Minute, replacement))
		if got := actionsOf(plan, ActionReturnToReserve); len(got) != 1 || *got[0].Host != (HostID{1}) || len(actionsOf(plan, ActionBuyReserve)) > 0 {
			t.Fatalf("once the replacement serves: %+v", plan.Actions)
		}
	})
	t.Run("a starting host never justifies draining a serving one", func(t *testing.T) {
		s := planSnapshot(t, idle(planHost(1, planSmall, FleetServing)), planHost(2, planLarge, FleetStarting))
		if plan := PlanFleet(planPolicy(small, FleetCapacity{}), s); len(actionsOf(plan, ActionDrain, ActionReturnToReserve)) > 0 {
			t.Fatalf("actions %+v", plan.Actions)
		}
	})
}

func TestPlanReturnsALeavingHostToTheReserveWhileTheReserveFallsShort(t *testing.T) {
	t.Parallel()
	p := planPolicy(FleetCapacity{}, small)
	p.Spot = MarketReserve{Stopped: HeadroomTarget{Floor: small}}
	hibernating := func(typ CatalogType, market Market) FleetHost {
		h := idle(planHost(1, typ, FleetServing))
		h.Market, h.HibernationConfigured = market, true
		return h
	}
	for _, c := range []struct {
		name string
		host FleetHost
		mode ReserveMode
	}{
		{"plain", idle(planHost(1, planSmall, FleetServing)), ReserveStop},
		{"on-demand, hibernation configured", hibernating(planFast, MarketOnDemand), ReserveHibernate},
		{"on-demand, 64 GiB", hibernating(planRoomy, MarketOnDemand), ReserveStop},
		{"Spot, hibernation configured", hibernating(planFast, MarketSpot), ReserveHibernate},
	} {
		s := planSnapshot(t, c.host)
		s.Offers.Catalog = append(s.Offers.Catalog, planFast, planRoomy)
		plan := PlanFleet(p, s)
		if got := actionsOf(plan, ActionReturnToReserve); len(got) != 1 || *got[0].Mode != c.mode || len(actionsOf(plan, ActionDrain)) > 0 {
			t.Errorf("%s: %+v", c.name, plan.Actions)
		}
	}
	s := planSnapshot(t, idle(planHost(1, planSmall, FleetServing)), planHost(2, planSmall, FleetStopped))
	if plan := PlanFleet(p, s); !slices.Equal(hostsOf(plan.Actions), []HostID{{1}}) || plan.Actions[0].Kind != ActionDrain {
		t.Fatalf("reserve already held: %+v", plan.Actions)
	}
	oneTime := idle(planHost(1, planSmall, FleetServing))
	oneTime.Market, oneTime.Stoppable = MarketSpot, false
	if plan := PlanFleet(p, planSnapshot(t, oneTime)); len(actionsOf(plan, ActionReturnToReserve)) > 0 || len(actionsOf(plan, ActionDrain)) != 1 {
		t.Fatalf("a one-time Spot host: %+v", plan.Actions)
	}
	t.Run("the costliest idle host leaves first", func(t *testing.T) {
		dear := planSmall
		dear.Name, dear.prices = "m.dear", [4]int64{500_000, 500_000, 500_000, 500_000}
		costly := idle(planHost(1, dear, FleetServing))
		cheap := idle(planHost(2, planSmall, FleetServing))
		s := planSnapshot(t, costly, cheap)
		s.Offers.Catalog = append(s.Offers.Catalog, dear)
		plan := PlanFleet(planPolicy(small, FleetCapacity{}), s)
		if got := hostsOf(plan.Actions); !slices.Equal(got, []HostID{{1}}) || plan.Actions[0].Kind != ActionDrain {
			t.Fatalf("actions %+v", plan.Actions)
		}
	})
	t.Run("an idle GPU host becomes its market's missing reserve", func(t *testing.T) {
		h := idle(planHost(1, mustType(t, "g6.4xlarge"), FleetServing))
		h.Market, h.GPU = MarketSpot, "L4"
		plan := PlanFleet(gpuPolicy(), gpuPlanSnapshot(t, h))
		var bought []string
		for _, a := range actionsOf(plan, ActionBuyReserve) {
			if a.Market.GPU == "L4" {
				bought = append(bought, a.Offer.Key())
			}
		}
		if got := hostsOf(actionsOf(plan, ActionReturnToReserve)); !slices.Equal(got, []HostID{h.ID}) || len(bought) > 0 {
			t.Fatalf("returned %v and bought L4 reserves %v, want the L4 host returned and none bought", got, bought)
		}
	})
}

func TestUncoveredHeadroomNamesTheExclusion(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		want    CapacityWait
		exclude func(*Policy, *OfferInputs)
	}{
		{WaitCooldown, func(_ *Policy, in *OfferInputs) {
			for _, typ := range in.Catalog {
				in.Cooldowns = append(in.Cooldowns, OfferCooldown{Region: "us-east-2", InstanceType: typ.Name, Market: MarketOnDemand, Until: offerNow.Add(time.Hour)})
			}
		}},
		{WaitQuota, func(_ *Policy, in *OfferInputs) {
			in.Quotas = []VCPUQuota{{Key: QuotaKey{Region: "us-east-2", Class: QuotaStandard, Market: MarketOnDemand}}}
		}},
		{WaitMargin, func(p *Policy, in *OfferInputs) { p.MarginPercent, in.OwnerPays = 100, false }},
		{WaitNoOffer, func(_ *Policy, in *OfferInputs) { in.Networks = nil }},
	} {
		p := planPolicy(small, FleetCapacity{})
		s := planSnapshot(t)
		c.exclude(&p, &s.Offers)
		plan := PlanFleet(p, s)
		if mp := marketPlan(t, plan, onDemand); mp.Reason != c.want || len(plan.Actions) > 0 {
			t.Errorf("want %q: reason %q, actions %+v", c.want, mp.Reason, plan.Actions)
		}
	}
}

func gpuPlanSnapshot(t *testing.T, hosts ...FleetHost) FleetSnapshot {
	s := planSnapshot(t, hosts...)
	s.Offers.Catalog = FleetCatalog()
	for typ, micros := range map[string]int64{"g6.xlarge": 300_000, "g6.4xlarge": 500_000, "g5.2xlarge": 500_000} {
		s.Offers.Spot = append(s.Offers.Spot, SpotQuote{Region: "us-east-2", ZoneID: "use2-az1", InstanceType: typ, HourlyMicros: micros, ObservedAt: offerNow})
	}
	return s
}

func gpuReserve(t *testing.T, id byte, market Market) FleetHost {
	h := planHost(id, mustType(t, "g6.xlarge"), FleetStopped)
	h.Market, h.GPU = market, "L4"
	return h
}

func spotCooled(model string) []OfferCooldown {
	var out []OfferCooldown
	for _, typ := range FleetCatalog() {
		if typ.GPU == model {
			out = append(out, OfferCooldown{Region: "us-east-2", InstanceType: typ.Name, Market: MarketSpot, Until: offerNow.Add(time.Hour)})
		}
	}
	return out
}

func gpuPolicy() Policy {
	p := planPolicy(FleetCapacity{}, FleetCapacity{})
	oneCard := func(vcpus int, gibs int64) CatalogType {
		return CatalogType{Topology: twoPerCore(vcpus), MemoryBytes: gibs * gib, GPUCount: 1}
	}
	p.LargestShape.SpotGPU, p.LargestShape.Cap = oneCard(8, 32).Usable(0), oneCard(32, 64).Usable(0)
	reserve := MarketReserve{Warm: HeadroomTarget{LoadPercent: 25}, Stopped: HeadroomTarget{LoadPercent: 50}, FitLargest: true}
	spot := reserve
	spot.AwaitReturn = true
	p.GPU = map[string]GPUReserve{}
	for _, model := range []string{"T4", "A10G", "L4"} {
		p.GPU[model] = GPUReserve{Spot: spot, OnDemand: reserve}
	}
	return p
}

func TestSpotGPUWorkBuysOnDemandOnlyWhenNoModelsSpotCanHostIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		cooled []string
		want   string
	}{{[]string{"L4"}, "A10G/spot"}, {[]string{"L4", "A10G"}, "L4/on_demand"}} {
		s := gpuPlanSnapshot(t)
		for _, model := range c.cooled {
			s.Offers.Cooldowns = append(s.Offers.Cooldowns, spotCooled(model)...)
		}
		g, _ := pendingOne(Requirement{Preemptible: true, GPUs: []string{"L4", "A10G"}, GPUCount: 1, CPUMillis: 1000, MemoryBytes: 4 * gib}, nil)
		s.Pending = []DemandGroup{g}
		var got []string
		for _, a := range actionsOf(PlanFleet(gpuPolicy(), s), ActionBuy) {
			if len(a.Containers) > 0 {
				got = append(got, a.Offer.Type.GPU+"/"+string(a.Offer.Market))
			}
		}
		if !slices.Equal(got, []string{c.want}) {
			t.Errorf("Spot of %v cooling: bought %v, want %s", c.cooled, got, c.want)
		}
	}
	t.Run("any-GPU work takes a reserved card the fleet holds, then the cheapest", func(t *testing.T) {
		need := Requirement{GPUs: []string{GPUAny}, GPUCount: 1, CPUMillis: 2000, MemoryBytes: 8 * gib}
		card := func(name, model string, micros int64) CatalogType {
			return CatalogType{Name: name, Topology: twoPerCore(8), MemoryBytes: 32 * gib, GPU: model, GPUCount: 1, prices: [4]int64{micros, micros, micros, micros}}
		}
		cheap, dear, unreserved := card("g.cheap", "cheap", 300_000), card("g.dear", "dear", 600_000), card("g.free", "free", 200_000)
		p := planPolicy(FleetCapacity{}, FleetCapacity{})
		p.GPU = map[string]GPUReserve{cheap.GPU: {}, dear.GPU: {}}
		loaded := func(typ CatalogType) FleetHost {
			h := planHost(1, typ, FleetServing)
			h.GPU, h.Load = typ.GPU, h.Usable
			return h
		}
		for _, c := range []struct {
			name  string
			hosts []FleetHost
			want  CatalogType
		}{
			{"no stock", nil, cheap},
			{"a dearer reserved card in stock", []FleetHost{loaded(dear)}, dear},
			{"a card left out of the reserves in stock", []FleetHost{loaded(unreserved)}, cheap},
		} {
			s := planSnapshot(t, c.hosts...)
			s.Offers.Catalog = []CatalogType{cheap, dear, unreserved}
			g, _ := pendingOne(need, nil)
			s.Pending = []DemandGroup{g}
			plan := PlanFleet(p, s)
			if got := boughtForWork(plan); !slices.Equal(got, []string{c.want.Name}) {
				t.Errorf("%s: bought %v, want %s", c.name, got, c.want.Name)
			}
		}
	})
	t.Run("the first listed model wins over a cheaper later one, and CPU work gets no GPU host", func(t *testing.T) {
		for _, c := range []struct {
			need Requirement
			want string
		}{
			{Requirement{GPUs: []string{"L40S", "L4"}, GPUCount: 1, CPUMillis: 1000, MemoryBytes: gib}, "L40S"},
			{Requirement{CPUMillis: 1000, MemoryBytes: gib}, ""},
		} {
			s := gpuPlanSnapshot(t)
			g, _ := pendingOne(c.need, nil)
			s.Pending = []DemandGroup{g}
			got := boughtForWork(PlanFleet(gpuPolicy(), s))
			if len(got) != 1 || mustType(t, got[0]).GPU != c.want {
				t.Errorf("work listing %v bought %v, want a host with GPU %q", c.need.GPUs, got, c.want)
			}
		}
	})
	t.Run("work falls through to the model it lists next", func(t *testing.T) {
		sold := enabledGPU(t)
		s := planSnapshot(t)
		s.Offers.Catalog, s.Offers.OwnerPays = FleetCatalog(), false
		g, _ := pendingOne(Requirement{GPUs: []string{comingSoonGPU(t), sold}, GPUCount: 1, CPUMillis: 2000, MemoryBytes: 8 * gib}, nil)
		s.Pending = []DemandGroup{g}
		p := planPolicy(FleetCapacity{}, FleetCapacity{})
		p.MarginPercent = 0
		plan := PlanFleet(p, s)
		if buys := actionsOf(plan, ActionBuy); len(buys) != 1 || buys[0].Offer.Type.GPU != sold || buys[0].Market != (ReserveMarket{GPU: sold}) {
			t.Fatalf("actions %+v", plan.Actions)
		}
	})
	t.Run("any-card Spot work borrows an on-demand reserve while every Spot refuses", func(t *testing.T) {
		s := gpuPlanSnapshot(t, gpuReserve(t, 2, MarketOnDemand))
		s.Offers.Spot = append(s.Offers.Spot, SpotQuote{Region: "us-east-2", ZoneID: "use2-az1", InstanceType: "g6e.xlarge", HourlyMicros: 300_000, ObservedAt: offerNow})
		for _, model := range []string{"T4", "A10G", "L4"} {
			s.Offers.Cooldowns = append(s.Offers.Cooldowns, spotCooled(model)...)
		}
		g, _ := pendingOne(Requirement{Preemptible: true, GPUs: []string{GPUAny}, GPUCount: 1, CPUMillis: 1000, MemoryBytes: 4 * gib}, nil)
		s.Pending = []DemandGroup{g}
		plan := PlanFleet(gpuPolicy(), s)
		if resumed := hostsOf(actionsOf(plan, ActionResume)); !slices.Equal(resumed, []HostID{{2}}) {
			t.Fatalf("resumed %v, bought %v, want the on-demand L4 reserve", resumed, boughtForWork(plan))
		}
	})
	t.Run("a cooling size steps up on Spot first", func(t *testing.T) {
		s := planSnapshot(t)
		s.Offers.Catalog = FleetCatalog()
		s = spotQuoted(spotQuoted(s, 300_000, "g6.xlarge", "g6.2xlarge", "g6.8xlarge", "g6.12xlarge", "g6.16xlarge", "g6.48xlarge"), 250_000, "g6.4xlarge")
		s.Offers.Cooldowns = cooling("g6.xlarge")
		g, _ := pendingOne(l4Job, nil)
		s.Pending = []DemandGroup{g}
		buys := actionsOf(PlanFleet(gpuPolicy(), s), ActionBuy)
		if len(buys) != 1 || buys[0].Offer.Market != MarketSpot || buys[0].Offer.Type.Name == "g6.xlarge" {
			t.Fatalf("g6.xlarge cooling: bought %+v, want the next size on Spot", buys)
		}
	})
}

var l4Job = Requirement{Preemptible: true, GPUs: []string{"L4"}, GPUCount: 1, CPUMillis: 2000, MemoryBytes: 13056 << 20}

func spotQuoted(s FleetSnapshot, micros int64, types ...string) FleetSnapshot {
	for _, typ := range types {
		s.Offers.Spot = append(s.Offers.Spot, SpotQuote{Region: "us-east-2", ZoneID: "use2-az1", InstanceType: typ, HourlyMicros: micros, ObservedAt: offerNow})
	}
	return s
}

func cooling(types ...string) []OfferCooldown {
	var out []OfferCooldown
	for _, typ := range types {
		out = append(out, OfferCooldown{Region: "us-east-2", InstanceType: typ, Market: MarketSpot, Until: offerNow.Add(time.Hour)})
	}
	return out
}

func TestSpotGPUWorkBuysAtALossOnlyWithinTheCapAndTheBudget(t *testing.T) {
	t.Parallel()
	sold := enabledGPU(t)
	card := func(name string, cards int, micros int64) CatalogType {
		return CatalogType{Name: name, Topology: twoPerCore(8 * cards), MemoryBytes: 32 * gib * int64(cards), GPU: sold, GPUCount: cards,
			prices: [4]int64{micros, micros, micros, micros}}
	}
	catalog := []CatalogType{card("one", 1, 1_600_000), card("four", 4, 6_400_000)}
	const cheap, dear = 200_000, 1_500_000
	for _, c := range []struct {
		name    string
		capPct  int64
		spent   int64
		cards   int
		waited  bool
		spot    int64
		refused bool
		want    Market
	}{
		{"loss under the cap", 100, 0, 1, true, cheap, true, MarketOnDemand},
		{"loss over the cap", 1, 0, 1, true, cheap, true, ""},
		{"budget spent", 100, 1_000_000, 1, true, cheap, true, ""},
		{"four cards under the cap", 60, 0, 4, true, cheap, true, MarketOnDemand},
		{"Spot wait not yet over", 100, 0, 1, false, cheap, true, ""},
		{"a loss on Spot before one on on-demand", 100, 0, 1, true, dear, false, MarketSpot},
	} {
		p := planPolicy(FleetCapacity{}, FleetCapacity{})
		p.MarginPercent, p.LossCapPercent, p.LossBudget = 0, c.capPct, 1_000_000
		s := planSnapshot(t)
		s.Offers.Catalog, s.Offers.OwnerPays, s.AtLossSpent = catalog, false, c.spent
		s.Offers.Rates = []billing.ComputeRate{
			{Class: billing.ClassAuto, GPU: billing.GPUType(sold), GPUCardHour: 1_000_000_000},
			{Class: billing.ClassNonPreemptible, GPU: billing.GPUType(sold), GPUCardHour: 1_000_000_000},
		}
		s = spotQuoted(spotQuoted(s, c.spot, "one"), 4*c.spot, "four")
		if c.refused {
			s.Offers.Cooldowns = cooling("one", "four")
		}
		id, since := uuid.New(), offerNow
		if c.waited {
			since = offerNow.Add(-p.SpotWait)
		}
		s.Pending = []DemandGroup{{Need: Requirement{Preemptible: true, GPUs: []string{sold}, GPUCount: c.cards, CPUMillis: 1000, MemoryBytes: 4 * gib},
			Containers: []PendingContainer{{ID: id, Since: since}}}}
		plan := PlanFleet(p, s)
		var bought Market
		for _, a := range actionsOf(plan, ActionBuy) {
			bought = a.Offer.Market
			if a.Reason != ReasonSpotWait {
				t.Errorf("%s: bought %s for %s, want the Spot wait, which its launch walk keeps", c.name, a.Offer.Type.Name, a.Reason)
			}
		}
		if bought != c.want {
			t.Errorf("%s: bought %q, want %q: %+v", c.name, bought, c.want, plan.Actions)
		}
		if w := waitOf(t, plan, id); !c.waited && (w.Wait == nil || *w.Wait != WaitCooldown) {
			t.Errorf("%s: wait %+v, want the cooling Spot pools", c.name, w)
		}
	}
}

func TestPlanUsesAComingHostBesideAReserveThatCannotRunTheWork(t *testing.T) {
	t.Parallel()
	coming, reserve := planHost(1, planSmall, FleetStarting), planHost(2, planSmall, FleetStopped)
	coming.PhaseAt = offerNow
	coming.Processor, reserve.Processor = "here", "elsewhere"
	g, id := pendingOne(Requirement{Processor: "here", CPUMillis: 1000, MemoryBytes: gib}, nil)
	s := planSnapshot(t, coming, reserve)
	s.Pending = []DemandGroup{g}
	plan := PlanFleet(planPolicy(FleetCapacity{}, small), s)
	if w := waitOf(t, plan, id); w.Host == nil || *w.Host != coming.ID {
		t.Fatalf("the container waits %+v with actions %+v, want the coming host", w, plan.Actions)
	}
}
