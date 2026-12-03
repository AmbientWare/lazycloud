package compute

import (
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestPlanCountsRunningHostsAgainstQuotasButNotStoppedReserves(t *testing.T) {
	t.Parallel()
	key := QuotaKey{Region: "us-east-2", Class: QuotaStandard, Market: MarketOnDemand}
	s := planSnapshot(t, planHost(1, planSmall, FleetServing), planHost(2, planSmall, FleetStopped))
	s.Offers.Quotas = []VCPUQuota{{Key: key, VCPUs: 48}}
	s.Hosts[0].Load = small
	whole := Requirement{CPUMillis: small.CPUMillis, MemoryBytes: small.MemoryBytes}
	s.Pending = []DemandGroup{{Need: whole, Containers: []PendingContainer{{ID: uuid.New(), Since: offerNow}, {ID: uuid.New(), Since: offerNow}, {ID: uuid.New(), Since: offerNow}}}}
	plan := PlanFleet(planPolicy(FleetCapacity{}, FleetCapacity{}), s)
	if len(actionsOf(plan, ActionResume)) != 1 || len(actionsOf(plan, ActionBuy)) != 1 {
		t.Fatalf("actions %+v", plan.Actions)
	}
	g, _ := pendingOne(Requirement{CPUMillis: 1000, MemoryBytes: gib}, nil)
	s.Pending = []DemandGroup{g, {Need: g.Need, Containers: []PendingContainer{{ID: uuid.New(), Since: offerNow}}}}
	s.Offers.Quotas[0].VCPUs = 16
	s.Hosts = s.Hosts[:1]
	if plan := PlanFleet(planPolicy(FleetCapacity{}, FleetCapacity{}), s); len(plan.Actions) > 0 {
		t.Fatalf("a full quota still buys: %+v", plan.Actions)
	}

	h := planHost(1, planSmall, FleetStopping)
	h.Market, h.StoppedAt = MarketSpot, new(offerNow.Add(-DefaultPolicy().Starts.SpotDisable))
	s = planSnapshot(t, h)
	s.Offers.Quotas = []VCPUQuota{{Key: QuotaKey{Region: "us-east-2", Class: QuotaStandard, Market: MarketSpot}, VCPUs: 16}}
	g, _ = pendingOne(Requirement{Preemptible: true, CPUMillis: 1000, MemoryBytes: gib}, nil)
	s.Pending = []DemandGroup{g}
	if plan := PlanFleet(planPolicy(FleetCapacity{}, FleetCapacity{}), s); !slices.Equal(hostsOf(actionsOf(plan, ActionResume)), []HostID{h.ID}) {
		t.Fatalf("actions %+v, want the stopping reserve that fills the quota resumed", plan.Actions)
	}
}
