package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// EndpointLoad is one edge's demand on one release: requests in flight,
// requests waiting for a container, and the largest demand within the
// release's keep-warm window.
type EndpointLoad struct {
	Release    uuid.UUID
	InFlight   int
	Waiting    int
	WindowPeak int
}

// EndpointLoadTTL is how long an edge's published demand counts without a
// renewal.
const EndpointLoadTTL = 15 * time.Second

// PublishEndpointLoads records edge's demand on each release in one
// statement. Planning wakes for wake, the releases that just gained waiting
// requests.
func (e *Execution) PublishEndpointLoads(ctx context.Context, edge uuid.UUID, loads []EndpointLoad, wake []uuid.UUID) error {
	if len(loads) == 0 {
		return nil
	}
	params := UpsertEndpointLoadsParams{
		ReleaseIds: make([]uuid.UUID, len(loads)),
		EdgeID:     edge,
		InFlight:   make([]int32, len(loads)),
		Waiting:    make([]int32, len(loads)),
		WindowPeak: make([]int32, len(loads)),
		TtlSeconds: EndpointLoadTTL.Seconds(),
	}
	for n, l := range loads {
		params.ReleaseIds[n] = l.Release
		params.InFlight[n] = arith.ClampInt32(max(l.InFlight, 0))
		params.Waiting[n] = arith.ClampInt32(max(l.Waiting, 0))
		params.WindowPeak[n] = arith.ClampInt32(max(l.WindowPeak, 0))
	}
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if err := e.queries.WithTx(tx).UpsertEndpointLoads(ctx, params); err != nil {
			return fmt.Errorf("upsert endpoint loads: %w", err)
		}
		payloads := make([]string, len(wake))
		for n, release := range wake {
			payloads[n] = release.String()
		}
		return database.NotifyAll(ctx, tx, database.ChannelExecution, payloads)
	})
	if err != nil {
		return fmt.Errorf("publish endpoint loads: %w", err)
	}
	return nil
}

// WaitingAtOtherEdges returns the requests for release that every edge but
// edge last published as waiting. max_pending_tasks bounds them together
// with edge's own.
func (e *Execution) WaitingAtOtherEdges(ctx context.Context, edge, release uuid.UUID) (int, error) {
	waiting, err := e.queries.WaitingAtOtherEdges(ctx, WaitingAtOtherEdgesParams{ReleaseID: release, EdgeID: edge})
	if err != nil {
		return 0, fmt.Errorf("read the other edges' waiting requests: %w", err)
	}
	return int(waiting), nil
}

// ReadyContainer is a ready serve container of an HTTP workload or pod.
type ReadyContainer struct {
	Release uuid.UUID
	// Version is 0 for a preview.
	Version   int
	Container ContainerID
	Host      uuid.UUID
	// Traceparent is the trace of the container's start.
	Traceparent string
}

// ReadyContainers lists the ready serve containers of every deployed
// release and preview of workload, newest version first and previews last.
func (e *Execution) ReadyContainers(ctx context.Context, workload uuid.UUID) ([]ReadyContainer, error) {
	rows, err := e.queries.ReadyContainers(ctx, workload)
	if err != nil {
		return nil, fmt.Errorf("list ready containers: %w", err)
	}
	out := make([]ReadyContainer, 0, len(rows))
	for _, row := range rows {
		out = append(out, ReadyContainer{
			Release: row.ReleaseID, Version: int(row.Version), Container: ContainerID(row.ID), Host: *row.HostID,
			Traceparent: pick.Value(row.Traceparent),
		})
	}
	return out, nil
}

// PlanServing decides how many containers each HTTP release and preview
// needs, under the same planning lock as Plan, so max_containers holds
// across scheduler replicas.
//
//   - A preview keeps one container while its lease lives.
//   - The active release of an HTTP workload gets clamp(ceil(max(demand,
//     window peak) / tasks_per_container), min, max), where demand and the
//     keep-warm window peak come from the edges' unexpired leases.
//   - A replaced release keeps its containers until the active release has a
//     ready one, so a deploy never drops traffic, then follows its own pinned
//     demand. Its keep-warm window does not count: only the active release
//     keeps containers warm.
//   - A release whose handler failed to load or that reached the start
//     failure limit gets none until it is replaced or RetryStarts retries it.
func (e *Execution) PlanServing(ctx context.Context, logger *slog.Logger) (PlanResult, error) {
	return planReleases(ctx, e, logger,
		func(ctx context.Context, q *Queries, after uuid.UUID) ([]ServingReleasesRow, error) {
			return q.ServingReleases(ctx, ServingReleasesParams{AfterID: after, BatchSize: planningBatch, StartFailureLimit: StartFailureLimit})
		},
		func(r ServingReleasesRow) ReleaseShape { return r.ReleaseShape }, e.planServing)
}

func (e *Execution) planServing(ctx context.Context, tx pgx.Tx, row ServingReleasesRow, plan *releasePlan) error {
	shape := row.ReleaseShape
	if shape.CpuMillis <= 0 || shape.MemoryBytes <= 0 {
		return errors.New("release spec has no resources")
	}
	leave, err := e.leaving(ctx, tx, plan, row.Leaving)
	if err != nil {
		return err
	}
	active, live := leave.counts(row.Pending, row.Starting, row.Ready, row.Draining)
	desired := servingDesired(row, active)
	room := int(row.MaxContainers) - live
	if row.Preview {
		room = 1 - live
	}
	pairs, grow := leave.starts(active, desired, room)
	if pairs+grow > 0 {
		return e.start(ctx, tx, plan, shape, shape.create(row.WorkspaceID, row.Slots),
			leave.unpaired[:pairs], pairs+grow, scaleUpFor(live == 0 && row.Demand == 0 && row.Peak == 0))
	}
	return e.trim(ctx, tx, plan, active-desired, row.Pending, e.drainExcess(ctx, tx, plan))
}

func servingDesired(row ServingReleasesRow, active int) int {
	switch {
	case row.Preview:
		if row.PreviewLive && !row.Failed {
			return 1
		}
		return 0
	case row.Stopping || row.Failed:
		return 0
	}
	if row.Active {
		demand := max(int(row.Demand), int(row.Peak))
		return desiredContainers(demand, int(row.TasksPerContainer), int(row.ReleaseShape.MinContainers), int(row.MaxContainers))
	}
	desired := desiredContainers(int(row.Demand), int(row.TasksPerContainer), 0, int(row.MaxContainers))
	if replacementReady := row.ActiveReady; replacementReady {
		return desired
	}
	return max(desired, active)
}

// AdmitCold asks billing whether the workspace may start a container of
// spec for a request that has none.
// It returns billing's Unsupported, PaymentRequired, LimitReached or
// Unavailable refusal.
func (e *Execution) AdmitCold(ctx context.Context, workspace uuid.UUID, spec apitypes.WorkloadSpec) error {
	req := billing.DeclaredBy(&spec.Resources, spec.Placement, spec.Autoscaler).Request(workspace)
	req.Cold = true
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if err := HoldWorkspaceImages(ctx, tx, identity.WorkspaceID(workspace), spec); err != nil {
			return err
		}
		_, err := billing.Admit(ctx, tx, req)
		return err
	})
	if err != nil {
		return fmt.Errorf("admit a cold request: %w", err)
	}
	return nil
}
