// Package scheduling owns placement: it matches pending containers to hosts
// with free capacity, fairly across workspaces. Execution decides how many
// containers exist; compute supplies hosts and their capacity.
package scheduling

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const placementBatch = 500

const diskWarm = time.Hour

// Scheduling is the placement owner.
type Scheduling struct {
	pool      *pgxpool.Pool
	queries   *Queries
	execution *execution.Execution
	logger    *slog.Logger
}

// NewScheduling returns the placement owner over pool. Execution evicts
// the CPU work whose room placed GPU work takes.
func NewScheduling(pool *pgxpool.Pool, exec *execution.Execution, logger *slog.Logger) *Scheduling {
	return &Scheduling{pool: pool, queries: New(pool), execution: exec, logger: logger}
}

// PlacementResult summarizes one placement pass.
type PlacementResult struct {
	// Skipped means another placer held the placement lock.
	Skipped bool
}

// Place assigns pending containers to online hosts until nothing more fits.
// Each batch runs in one transaction under the placement lock: it reads host
// capacity net of every live container, best-fit packs the batch in
// round-robin order, assigns with a conditional update and evicts the CPU
// work whose room assigned GPU work takes. Containers that fit nowhere stay
// pending until capacity frees up.
func (s *Scheduling) Place(ctx context.Context) (PlacementResult, error) {
	var result PlacementResult
	for {
		batch, err := s.placeBatch(ctx)
		if err != nil {
			return result, err
		}
		if batch.skipped {
			result.Skipped = true
			return result, nil
		}
		for _, a := range batch.assigned {
			s.logger.InfoContext(ctx, "container assigned", "container_id", a.ID, "release_id", a.ReleaseID, "host_id", a.HostID)
			traceAssignment(ctx, a)
		}
		if batch.considered < placementBatch || len(batch.assigned) == 0 {
			return result, nil
		}
	}
}

type placeBatchResult struct {
	skipped    bool
	considered int
	assigned   []AssignContainersRow
}

func (s *Scheduling) placeBatch(ctx context.Context) (placeBatchResult, error) {
	var out placeBatchResult
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		out = placeBatchResult{}
		q := s.queries.WithTx(tx)
		locked, err := q.TryPlacementLock(ctx)
		if err != nil {
			return fmt.Errorf("try placement lock: %w", err)
		}
		if !locked {
			out.skipped = true
			return nil
		}
		hosts, err := compute.AvailableCapacity(ctx, tx)
		if err != nil {
			return err
		}
		if len(hosts) == 0 {
			return nil
		}
		var maxCPU cpu.Millis
		var maxMemory int64
		for _, h := range hosts {
			maxCPU, maxMemory = max(maxCPU, h.FreeCPUMillis), max(maxMemory, h.FreeMemoryBytes)
		}
		pending, err := q.PendingContainers(ctx, PendingContainersParams{
			MaxFreeCpuMillis: maxCPU, MaxFreeMemoryBytes: maxMemory, Targets: targets(hosts), BatchSize: placementBatch,
			DiskWarmSeconds: diskWarm.Seconds(),
		})
		if err != nil {
			return fmt.Errorf("list pending containers: %w", err)
		}
		out.considered = len(pending)
		packed, err := packedOn(ctx, q, hosts, pending)
		if err != nil {
			return err
		}
		ids, hostIDs, victims := pack(hosts, pending, packed)
		if len(ids) == 0 {
			return nil
		}
		assigned, err := q.AssignContainers(ctx, AssignContainersParams{Ids: ids, HostIds: hostIDs, DatabaseFeature: string(compute.AgentDatabaseIdentity)})
		if err != nil {
			return fmt.Errorf("assign containers: %w", err)
		}
		var notify []string
		var evict []uuid.UUID
		for _, a := range assigned {
			if a.HostID != nil {
				notify = append(notify, a.HostID.String())
			}
			evict = append(evict, victims[a.ID]...)
		}
		if err := s.execution.EvictContainers(ctx, tx, evict); err != nil {
			return err
		}
		out.assigned = assigned
		return database.NotifyAll(ctx, tx, database.ChannelHost, notify)
	})
	if err != nil {
		return placeBatchResult{}, fmt.Errorf("placement batch: %w", err)
	}
	return out, nil
}

func targets(hosts []compute.HostCapacity) []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, h := range hosts {
		switch h.Kind {
		case compute.KindPlatform:
			add("platform")
		case compute.KindConnection:
			if h.Connection != nil {
				add("connection:" + h.Connection.String())
			}
		case compute.KindMachine:
			for _, ws := range h.Workspaces {
				add("machine:" + ws.String() + ":" + h.Name)
			}
		}
	}
	return out
}

func requirement(c PendingContainersRow) compute.Requirement {
	return compute.Requirement{
		Workspace: c.WorkspaceID, Connection: c.ConnectionID, Machine: c.Machine, Region: c.Region, Zone: c.Zone,
		Processor:   cpu.Processor(c.Processor),
		Preemptible: c.Preemptible, GPUs: c.Gpus, GPUCount: int(c.GpuCount),
		CPUMillis: c.CpuMillis, MemoryBytes: c.MemoryBytes, Disks: int(c.Disks), Prefer: (*compute.HostID)(c.WarmDiskHost),
		Read: compute.VolumeReadOf(c.ReadRegion, c.ReadBytes), Packs: c.Packs, Database: c.DatabaseID != nil,
	}
}

func packedOn(ctx context.Context, q *Queries, hosts []compute.HostCapacity, pending []PendingContainersRow) (map[compute.HostID][]PackedContainersRow, error) {
	var ids []uuid.UUID
	if slices.ContainsFunc(pending, func(c PendingContainersRow) bool { return requirement(c).GPUsNeeded() > 0 }) {
		for _, h := range hosts {
			if !h.Packed.Empty() {
				ids = append(ids, uuid.UUID(h.Host))
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.PackedContainers(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list packed containers: %w", err)
	}
	out := map[compute.HostID][]PackedContainersRow{}
	for _, r := range rows {
		out[compute.HostID(r.HostID)] = append(out[compute.HostID(r.HostID)], r)
	}
	return out, nil
}

func pack(hosts []compute.HostCapacity, pending []PendingContainersRow, packed map[compute.HostID][]PackedContainersRow) (ids, hostIDs []uuid.UUID, victims map[uuid.UUID][]uuid.UUID) {
	victims = map[uuid.UUID][]uuid.UUID{}
	free := slices.Clone(hosts)
	bought := func(c PendingContainersRow) int {
		if c.Bought == nil {
			return -1
		}
		return slices.IndexFunc(free, func(h compute.HostCapacity) bool { return h.Host == compute.HostID(*c.Bought) })
	}
	floor := compute.DefaultPolicy().OnDemand.Warm.Floor
	for _, c := range boughtHostsFirstThenOnDemand(free, pending, bought) {
		need := requirement(c)
		best := bought(c)
		switch {
		case need.Database && (best < 0 || !free[best].Fits(need)):
			continue
		case best < 0 || !free[best].Fits(need):
			best = compute.ChooseHost(free, need, floor)
		}
		if best < 0 {
			continue
		}
		h, left, evicts, fits := evictPackedUntilFits(free[best], need, packed[free[best].Host])
		if !fits {
			continue
		}
		h.Reserve(need)
		free[best] = h
		if len(evicts) > 0 {
			packed[h.Host] = left
			victims[c.ID] = evicts
		}
		ids = append(ids, c.ID)
		hostIDs = append(hostIDs, uuid.UUID(h.Host))
	}
	return ids, hostIDs, victims
}

func boughtHostsFirstThenOnDemand(free []compute.HostCapacity, pending []PendingContainersRow, bought func(PendingContainersRow) int) []PendingContainersRow {
	var rest []PendingContainersRow
	order := make([]PendingContainersRow, 0, len(pending))
	for _, c := range pending {
		if i := bought(c); i >= 0 && free[i].Fits(requirement(c)) {
			order = append(order, c)
			continue
		}
		rest = append(rest, c)
	}
	slices.SortStableFunc(rest, func(a, b PendingContainersRow) int {
		return cmp.Compare(boolRank(a.Preemptible), boolRank(b.Preemptible))
	})
	return append(order, rest...)
}

func evictPackedUntilFits(h compute.HostCapacity, need compute.Requirement, packed []PackedContainersRow) (compute.HostCapacity, []PackedContainersRow, []uuid.UUID, bool) {
	var evicts []uuid.UUID
	for ; h.Evicts(need) && len(packed) > 0; packed = packed[1:] {
		h.Evict(compute.FleetCapacity{CPUMillis: packed[0].CpuMillis, MemoryBytes: packed[0].MemoryBytes})
		evicts = append(evicts, packed[0].ID)
	}
	return h, packed, evicts, !h.Evicts(need)
}

func traceAssignment(ctx context.Context, a AssignContainersRow) {
	if a.Traceparent == nil {
		return
	}
	attrs := []attribute.KeyValue{telemetry.Container(a.ID.String())}
	if a.HostID != nil {
		attrs = append(attrs, telemetry.Host(a.HostID.String()))
	}
	_, span := telemetry.StartFor(ctx, *a.Traceparent, "scheduling.placement",
		trace.WithTimestamp(a.CreatedAt), trace.WithAttributes(attrs...))
	span.End()
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
