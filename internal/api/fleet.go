package api

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func fleetCapacityOut(c compute.FleetCapacity) apitypes.FleetCapacity {
	return apitypes.FleetCapacity{CpuMillis: int64(c.CPUMillis), MemoryMib: c.MemoryBytes >> 20, GpuCount: c.GPUs}
}

func (s *server) GetFleet(ctx context.Context, _ GetFleetRequestObject) (GetFleetResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	fleet, err := s.owners.Compute.Fleet(ctx)
	if err != nil {
		return nil, err
	}
	out := GetFleet200JSONResponse{ObservedAt: fleet.ObservedAt}
	if p := fleet.Plan; p != nil {
		plan := &apitypes.FleetPlan{GeneratedAt: p.GeneratedAt, ExpiresAt: p.ExpiresAt, Markets: []apitypes.FleetMarket{}}
		for _, m := range p.Markets {
			market := apitypes.FleetMarket{
				Preemptible: m.Preemptible, GpuType: m.GPUType, WarmFree: fleetCapacityOut(m.WarmFree),
				WarmTarget: fleetCapacityOut(m.WarmTarget), ReserveReady: fleetCapacityOut(m.ReserveReady),
				ReserveTarget: fleetCapacityOut(m.StoppedTarget), States: []apitypes.FleetStateCapacity{}, Reason: m.Reason.OperatorMessage(),
			}
			var allocated compute.FleetCapacity
			for _, st := range m.States {
				market.States = append(market.States, apitypes.FleetStateCapacity{
					State: apitypes.FleetState(st.State), Machines: st.Machines,
					Capacity: fleetCapacityOut(st.Capacity), Allocated: fleetCapacityOut(st.Allocated),
				})
				allocated = allocated.Plus(st.Allocated)
			}
			market.Allocated = fleetCapacityOut(allocated)
			plan.Markets = append(plan.Markets, market)
		}
		out.Plan = plan
	}
	if r := fleet.Release; r != nil {
		out.Release = &apitypes.FleetRelease{Complete: r.Complete, Phases: r.Phases, Version: r.Version}
	}
	return out, nil
}

func (s *server) ListFleetNodes(ctx context.Context, req ListFleetNodesRequestObject) (ListFleetNodesResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	var after uuid.UUID
	if err := apitypes.DecodeCursor(pick.Value(req.Params.Cursor), &after); err != nil {
		return nil, err
	}
	limit := pick.Or(req.Params.Limit, defaultLimit)
	nodes, err := s.owners.Compute.FleetNodes(ctx, after, limit+1)
	if err != nil {
		return nil, err
	}
	out := ListFleetNodes200JSONResponse{Nodes: []apitypes.FleetNode{}, ObservedAt: time.Now()}
	nodes, out.NextCursor = pageOf(nodes, limit, func(n compute.FleetNode) any { return uuid.UUID(n.ID) })
	for _, n := range nodes {
		node := apitypes.FleetNode{
			Id: uuid.UUID(n.ID), Provider: apitypes.FleetNodeProvider(n.Provider), Region: n.Region,
			InstanceType: n.InstanceType, Preemptible: n.Preemptible, GpuType: n.GPUType, State: apitypes.FleetState(n.State),
			Capacity: fleetCapacityOut(n.Capacity), Allocated: fleetCapacityOut(n.Allocated), Containers: n.Containers,
			Ready: n.Ready, InstanceId: &n.InstanceID,
		}
		if n.Enrolled {
			id := n.ID.String()
			node.MachineId = &id
		}
		out.Nodes = append(out.Nodes, node)
	}
	return out, nil
}

func (s *server) GetFleetSpend(ctx context.Context, _ GetFleetSpendRequestObject) (GetFleetSpendResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	spend, err := s.owners.Compute.FleetSpend(ctx)
	if err != nil {
		return nil, err
	}
	return GetFleetSpend200JSONResponse{
		ObservedAt: spend.ObservedAt, HourlyMicros: spend.HourlyMicros(), LastDayMicros: spend.WindowMicros,
		Running: apitypes.FleetSpendShare{Hosts: spend.Running.Hosts, HourlyMicros: spend.Running.HourlyMicros},
		Stopped: apitypes.FleetSpendShare{Hosts: spend.Stopped.Hosts, HourlyMicros: spend.Stopped.HourlyMicros},
	}, nil
}

func (s *server) GetFleetGuard(ctx context.Context, _ GetFleetGuardRequestObject) (GetFleetGuardResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	g, err := s.owners.Compute.FleetGuard(ctx)
	return GetFleetGuard200JSONResponse(g), err
}

func (s *server) SetFleetGuard(ctx context.Context, req SetFleetGuardRequestObject) (SetFleetGuardResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	if err := s.owners.Compute.SetFleetGuard(ctx, *req.Body); err != nil {
		return nil, err
	}
	g, err := s.owners.Compute.FleetGuard(ctx)
	return SetFleetGuard200JSONResponse(g), err
}

func (s *server) StopFleet(ctx context.Context, _ StopFleetRequestObject) (StopFleetResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	if err := s.owners.Compute.StopFleet(ctx); err != nil {
		return nil, err
	}
	g, err := s.owners.Compute.FleetGuard(ctx)
	return StopFleet200JSONResponse(g), err
}

func (s *server) ResumeFleet(ctx context.Context, _ ResumeFleetRequestObject) (ResumeFleetResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	if err := s.owners.Compute.ResumeFleet(ctx); err != nil {
		return nil, err
	}
	g, err := s.owners.Compute.FleetGuard(ctx)
	return ResumeFleet200JSONResponse(g), err
}
