package compute

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// FleetState is a platform host's place in the fleet, as administrators see
// it.
type FleetState string

const (
	FleetServing     FleetState = "serving"
	FleetStarting    FleetState = "starting"
	FleetDraining    FleetState = "draining"
	FleetUnavailable FleetState = "unavailable"
	FleetTerminating FleetState = "terminating"
)

// FleetCapacity is CPU, memory and GPUs.
type FleetCapacity struct {
	CPUMillis   cpu.Millis `json:"cpu_millis"`
	MemoryBytes int64      `json:"memory_bytes"`
	GPUs        int        `json:"gpus"`
}

// FleetNode is one platform host with an instance.
type FleetNode struct {
	ID           HostID
	Enrolled     bool
	InstanceID   string
	Provider     Provider
	Region       string
	InstanceType string
	Preemptible  bool
	GPUType      string
	State        FleetState
	Capacity     FleetCapacity
	Allocated    FleetCapacity
	Containers   int
	// Ready is a serving host on the agent release it should run, or a
	// stopped reserve prepared for that release.
	Ready bool
}

// FleetStateCapacity totals one state's hosts in a market.
type FleetStateCapacity struct {
	State     FleetState    `json:"state"`
	Machines  int           `json:"machines"`
	Capacity  FleetCapacity `json:"capacity"`
	Allocated FleetCapacity `json:"allocated"`
}

// FleetRelease is the agent rollout over platform hosts.
type FleetRelease struct {
	Version  string
	Complete bool
	// Phases counts connected hosts on the release (current), on another
	// version (updating), reserves (reserve) and other enrolled hosts
	// (offline).
	Phases map[string]int
}

// FleetPublication is the plan the fleet planning pass last published,
// while it is current.
type FleetPublication struct {
	GeneratedAt time.Time
	ExpiresAt   time.Time
	Markets     []PublishedMarket
}

// FleetSummary is the platform fleet for administrators.
type FleetSummary struct {
	ObservedAt time.Time
	// Plan is nil while no market has a current plan.
	Plan    *FleetPublication
	Release *FleetRelease
}

// FleetNodes lists live platform hosts with an instance, by id after the
// cursor.
func (c *Compute) FleetNodes(ctx context.Context, after uuid.UUID, limit int) ([]FleetNode, error) {
	rows, err := c.queries.PlatformHosts(ctx, PlatformHostsParams{AfterID: after, MaxRows: arith.ClampInt32(limit)})
	if err != nil {
		return nil, fmt.Errorf("list platform hosts: %w", err)
	}
	now := time.Now()
	out := make([]FleetNode, 0, len(rows))
	for _, r := range rows {
		n := FleetNode{
			ID: HostID(r.ID), Enrolled: r.Enrolled, InstanceID: r.InstanceID, Provider: Provider(r.Provider),
			Region: r.Region, InstanceType: r.InstanceType, Preemptible: pick.Value(r.Market) == string(MarketSpot),
			GPUType: r.GpuType, Capacity: FleetCapacity{CPUMillis: r.CpuMillis, MemoryBytes: r.MemoryBytes, GPUs: int(r.GpuCount)},
			Allocated:  FleetCapacity{CPUMillis: cpu.Millis(r.UsedCpu), MemoryBytes: r.UsedMemory, GPUs: int(r.UsedGpus)},
			Containers: int(r.Containers),
			State: fleetStateOf(hostStanding{
				Phase: r.Phase, CapacityState: r.CapacityState, ImageEvidence: r.ImageEvidence,
				ReserveMode: r.ReserveMode, Connected: connected(r.State, r.LastSeenAt, now),
			}),
		}
		switch n.State {
		case FleetServing:
			n.Ready = r.AgentCurrent
		case FleetStopped, FleetHibernateUnverified, FleetImageSaved:
			n.Ready = r.PreparedCurrent
		case FleetStarting, FleetDraining, FleetPreparing, FleetStopping, FleetUnavailable, FleetTerminating:
		}
		out = append(out, n)
	}
	return out, nil
}

// Fleet returns the platform fleet's current published plan, CPU markets
// first, and the agent rollout. A market whose plan expired is left out.
func (c *Compute) Fleet(ctx context.Context) (FleetSummary, error) {
	summary := FleetSummary{ObservedAt: time.Now()}
	markets, err := c.PublishedPlan(ctx)
	if err != nil {
		return FleetSummary{}, err
	}
	var newest time.Time
	for _, m := range markets {
		if m.GeneratedAt.After(newest) {
			newest = m.GeneratedAt
		}
	}
	markets = slices.DeleteFunc(markets, func(m PublishedMarket) bool {
		return !m.GeneratedAt.Equal(newest) || !summary.ObservedAt.Before(m.ExpiresAt)
	})
	if len(markets) > 0 {
		summary.Plan = &FleetPublication{GeneratedAt: newest, ExpiresAt: markets[0].ExpiresAt, Markets: markets}
	}
	slices.SortFunc(markets, func(a, b PublishedMarket) int {
		if a.GPUType != b.GPUType {
			return strings.Compare(a.GPUType, b.GPUType)
		}
		if a.Preemptible != b.Preemptible {
			if a.Preemptible {
				return -1
			}
			return 1
		}
		return 0
	})
	release, err := c.TargetRelease(ctx)
	if errors.Is(err, ErrNotFound) {
		return summary, nil
	}
	if err != nil {
		return FleetSummary{}, err
	}
	rows, err := c.queries.FleetRollout(ctx, summary.ObservedAt.Add(-LivenessTimeout))
	if err != nil {
		return FleetSummary{}, fmt.Errorf("count the agent rollout: %w", err)
	}
	rollout := &FleetRelease{Version: release.Version, Phases: map[string]int{}}
	for _, r := range rows {
		if phase := rolloutPhase(r); phase != "" {
			rollout.Phases[phase] += int(r.Hosts)
		}
	}
	rollout.Complete = rollout.Phases["updating"] == 0
	summary.Release = rollout
	return summary, nil
}

func rolloutPhase(r FleetRolloutRow) string {
	state := fleetStateOf(hostStanding{
		Phase: r.Phase, CapacityState: r.CapacityState, ImageEvidence: r.ImageEvidence,
		ReserveMode: r.ReserveMode, Connected: r.Connected,
	})
	if state == FleetServing || state == FleetDraining {
		if r.AgentCurrent {
			return "current"
		}
		return "updating"
	}
	switch Phase(r.Phase) {
	case PhasePreparing, PhaseStopping, PhaseStopped:
		return "reserve"
	case PhaseRequested, PhaseProvisioning, PhaseBooting, PhaseJoining, PhaseReady, PhaseDraining, PhaseResuming,
		PhaseTerminating, PhaseDeleted, PhaseFailed:
	}
	if r.Enrolled {
		return "offline"
	}
	return ""
}
