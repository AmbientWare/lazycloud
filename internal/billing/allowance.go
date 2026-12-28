package billing

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/rootdisk"
)

type Declared struct {
	// GPUs is the cards each container holds; 0 is a CPU container.
	GPUs int
	// GPUModels are the models the work accepts; empty or GPUAny accepts
	// any model the account may use.
	GPUModels []GPUType
	// Pinned marks placement in a chosen region or zone.
	Pinned bool
	// Machine marks work pinned to a joined machine.
	Machine       bool
	MinContainers int
}

// DeclaredBy is what a workload with these sections declares. A container
// holds gpu_count cards, else one when the workload names a model.
func DeclaredBy(resources *apitypes.Resources, placement *apitypes.Placement, autoscaler *apitypes.Autoscaler) Declared {
	var d Declared
	if r := resources; r != nil {
		switch {
		case r.GpuCount != nil && *r.GpuCount > 0:
			d.GPUs = *r.GpuCount
		case r.Gpu != nil && len(*r.Gpu) > 0:
			d.GPUs = 1
		}
		if r.Gpu != nil {
			for _, g := range *r.Gpu {
				d.GPUModels = append(d.GPUModels, GPUType(g))
			}
		}
	}
	if p := placement; p != nil {
		d.Pinned = (p.Region != nil && *p.Region != "") || (p.AvailabilityZone != nil && *p.AvailabilityZone != "")
		d.Machine = p.Machine != nil && *p.Machine != ""
	}
	if a := autoscaler; a != nil && a.MinContainers != nil {
		d.MinContainers = *a.MinContainers
	}
	return d
}

// Request is the admission request for d's work in workspace, starting
// nothing.
func (d Declared) Request(workspace uuid.UUID) Request {
	return Request{Workspace: workspace, GPUs: d.GPUs, GPUModels: d.GPUModels, Pinned: d.Pinned, Machine: d.Machine}
}

// Refusal is a plan rule a workload breaks. Message names the limit and
// Remedy how the account lifts it.
type Refusal struct {
	Gate    apitypes.DeploymentGate
	Message string
	Remedy  string
}

func (r Refusal) sentence() string { return r.Message + "; " + r.Remedy }

// The concurrency pools warm minimums hold: CPU containers, and the cards
// of GPU containers.
const (
	CPUPool = iota
	GPUPool
	pools
)

func poolUnit(pool int) string {
	if pool == GPUPool {
		return "GPUs"
	}
	return "containers"
}

// WarmFloors is what warm minimums hold of each pool.
type WarmFloors [pools]int

func (d Declared) WarmFloors() WarmFloors {
	var f WarmFloors
	if d.GPUs == 0 {
		f[CPUPool] = d.MinContainers
	} else {
		f[GPUPool] = d.MinContainers * d.GPUs
	}
	return f
}

// Add is f and g held together.
func (f WarmFloors) Add(g WarmFloors) WarmFloors {
	for p := range pools {
		f[p] += g[p]
	}
	return f
}

func (e Entitlements) poolLimit(pool int) int {
	if pool == GPUPool {
		return e.MaxGPUs
	}
	return e.MaxCPUContainers
}

func (e Entitlements) holdsDisk(declaredBytes int64) bool {
	return declaredBytes <= int64(e.MaxWorkspaceDiskGiB)*bytesPerGiB
}

type Replacing struct {
	App       string
	Workloads []WorkloadKey
	Prune     bool
}

type WorkloadKey struct{ Kind, Name string }

// Allowance is what a workspace's account may deploy, read once for a
// deploy. Funds are not part of it: they change after a deploy, so Admit
// checks them at each start.
type Allowance struct {
	s         standing
	connected bool
	held      WarmFloors
}

func ReadAllowance(ctx context.Context, db DBTX, workspace uuid.UUID, replacing Replacing) (Allowance, error) {
	q := New(db)
	ws, err := q.AdmissionWorkspace(ctx, workspace)
	if err != nil {
		return Allowance{}, fmt.Errorf("read workspace owner: %w", err)
	}
	s, err := readStanding(ctx, q, ws.UserID)
	if err != nil {
		return Allowance{}, err
	}
	listed := make([]string, len(replacing.Workloads))
	for n, w := range replacing.Workloads {
		listed[n] = w.Kind + "/" + w.Name
	}
	held, err := readHeldWarmFloors(ctx, q, HeldWarmFloorsParams{
		UserID: ws.UserID, WorkspaceID: workspace, App: replacing.App, WholeApp: replacing.Prune, Workloads: listed,
	})
	if err != nil {
		return Allowance{}, err
	}
	return Allowance{s: s, connected: ws.Connected, held: held}, nil
}

func readHeldWarmFloors(ctx context.Context, q *Queries, p HeldWarmFloorsParams) (WarmFloors, error) {
	held, err := q.HeldWarmFloors(ctx, p)
	if err != nil {
		return WarmFloors{}, fmt.Errorf("read held warm minimums: %w", err)
	}
	return WarmFloors{CPUPool: int(held.CpuContainers), GPUPool: int(held.Gpus)}, nil
}

// FloorRefusals refuse, in each pool the declared warm minimums hold, the
// minimums that together with the account's others pass its limit.
func (a Allowance) FloorRefusals(declared WarmFloors) [pools]*Refusal {
	return a.poolRefusals(declared, func(total, limit int, unit string) (string, string) {
		return fmt.Sprintf("min_containers across this account's workloads keeps %d %s running, more than the %d the plan allows", total, unit, limit),
			fmt.Sprintf("lower min_containers until they keep %d fewer %s", total-limit, unit)
	})
}

func (a Allowance) ScaleRefusal(scaled WarmFloors) error {
	refused := a.poolRefusals(scaled, func(total, limit int, unit string) (string, string) {
		return fmt.Sprintf("this scale and the account's warm minimums would keep %d %s running, more than the %d the plan allows", total, unit, limit),
			fmt.Sprintf("scale to %d fewer %s", total-limit, unit)
	})
	for _, r := range refused {
		if r != nil {
			return &apitypes.Error{Code: apitypes.LimitReached, Message: r.sentence()}
		}
	}
	return nil
}

func (a Allowance) poolRefusals(added WarmFloors, explain func(total, limit int, unit string) (message, remedy string)) [pools]*Refusal {
	var out [pools]*Refusal
	total := a.held.Add(added)
	for p := range pools {
		limit := a.s.entitlements.poolLimit(p)
		if added[p] == 0 || total[p] <= limit {
			continue
		}
		message, remedy := explain(total[p], limit, poolUnit(p))
		out[p] = &Refusal{
			Gate: apitypes.WarmFloor, Message: message,
			Remedy: a.s.lift(func(e Entitlements) bool { return e.poolLimit(p) >= total[p] }, remedy),
		}
	}
	return out
}

// Refusals are the plan rules d breaks.
func (a Allowance) Refusals(d Declared) []Refusal {
	s, e := a.s, a.s.entitlements
	fleet := !d.Machine && !a.connected
	var out []Refusal
	if d.Pinned && !e.RegionSelection {
		out = append(out, s.regionRefusal())
	}
	if d.GPUs == 0 {
		return out
	}
	if fleet {
		if err := unoffered(d.GPUModels); err != nil {
			out = append(out, Refusal{Gate: apitypes.GpuUnavailable, Message: err.Error(), Remedy: "name a model LazyCloud's machines offer"})
		}
	}
	if _, refused := e.gpuModels(d.GPUModels, fleet); refused != nil {
		out = append(out, s.gpuModelRefusal(*refused))
	}
	if d.GPUs > e.MaxGPUs {
		out = append(out, Refusal{
			Gate:    apitypes.GpuCount,
			Message: fmt.Sprintf("each container holds %d GPUs, more than the %d the plan allows", d.GPUs, e.MaxGPUs),
			Remedy: s.lift(func(e Entitlements) bool { return e.MaxGPUs >= d.GPUs },
				fmt.Sprintf("lower gpu_count to %d", e.MaxGPUs)),
		})
	}
	return out
}

// DiskRefusal is the refusal of disks that would declare declaredBytes in
// the workspace, or nil when the plan allows them.
func (a Allowance) DiskRefusal(declaredBytes int64) *Refusal {
	return a.s.diskRefusal(declaredBytes)
}

func (s standing) regionRefusal() Refusal {
	return Refusal{
		Gate:    apitypes.RegionSelection,
		Message: fmt.Sprintf("the %s plan does not include region or availability zone selection", s.plan.Name),
		Remedy:  s.lift(func(e Entitlements) bool { return e.RegionSelection }, "remove the region and availability zone"),
	}
}

func (s standing) gpuModelRefusal(model GPUType) Refusal {
	return Refusal{
		Gate:    apitypes.GpuModel,
		Message: fmt.Sprintf("this account can use %s, not %s", joinModels(s.entitlements.GPUTypes), model),
		Remedy:  s.lift(func(e Entitlements) bool { return slices.Contains(e.GPUTypes, model) }, "choose one of those models"),
	}
}

func (s standing) diskRefusal(declaredBytes int64) *Refusal {
	allows := func(e Entitlements) bool { return e.holdsDisk(declaredBytes) }
	if allows(s.entitlements) {
		return nil
	}
	return &Refusal{
		Gate: apitypes.DiskAllowance,
		Message: fmt.Sprintf("this workspace's disks, those of its databases included, would declare %s GiB, more than its plan allows (%d GiB)",
			rootdisk.GiB(declaredBytes), s.entitlements.MaxWorkspaceDiskGiB),
		Remedy: s.lift(allows, "delete disks or databases it no longer needs or declare smaller ones"),
	}
}

// lift is how the account gets entitlements that allows: a saved card on
// its plan, else the cheapest plan above its own; fallback when neither
// does.
func (s standing) lift(allows func(Entitlements) bool, fallback string) string {
	if s.complimentary {
		return fallback
	}
	if !s.hasCard && allows(s.plan.Entitlements) {
		return "add a payment method"
	}
	above := false
	for _, plan := range Plans() {
		if above && allows(plan.Entitlements) {
			return "upgrade to " + plan.Name
		}
		above = above || plan.ID == s.plan.ID
	}
	return fallback
}
