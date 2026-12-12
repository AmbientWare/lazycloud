package billing

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	// maxCostWindow bounds one cost question: a year of days, scanned over
	// the payer index.
	maxCostWindow    = 400 * 24 * time.Hour
	maxCostIntervals = 400
	costReadTimeout  = 30 * time.Second
	costClientCheck  = time.Second
	// queryCanceled is the SQLSTATE of a statement PostgreSQL stopped at
	// its statement_timeout.
	queryCanceled = "57014"
)

// ErrCostWindowTooLarge answers a cost read the server stopped at its bound:
// the same question would be stopped again, so the caller asks for less.
var ErrCostWindowTooLarge error = &apitypes.Error{
	Code: apitypes.Unavailable, Message: "this window holds too much usage to answer in time; ask for a shorter one",
}

// CostQuery selects the account's usage cost over [Start, End).
type CostQuery struct {
	Start, End time.Time
	GroupBy    apitypes.UsageCostGroup
	Workspace  *uuid.UUID
	App        *uuid.UUID
	Workload   *uuid.UUID
	Category   *apitypes.UsageCostCategory
	Cursor     string
	Limit      int
}

type costCursor struct {
	Cost      int64     `json:"c"`
	Workspace uuid.UUID `json:"w"`
	App       uuid.UUID `json:"a"`
	Workload  uuid.UUID `json:"l"`
	Task      uuid.UUID `json:"t"`
	Category  string    `json:"g"`
	Storage   uuid.UUID `json:"d"`
	Build     uuid.UUID `json:"b"`
}

func checkWindow(start, end time.Time) error {
	if !end.After(start) {
		return apitypes.Invalid("a cost window must end after it starts")
	}
	if end.Sub(start) > maxCostWindow {
		return apitypes.Invalid("a cost window may span at most 400 days")
	}
	return nil
}

// Costs is one page of what the account's usage cost, grouped by app or by
// workload, most expensive first, with the whole window's total. The
// account pays for every workspace it owns, so rows carry their workspace.
// Each disk and each volume is its own row, and an app's artifacts are its
// own row by workload. A database is one row holding every node's
// compute, its volumes and its backups. The account's seats are one row in
// no workspace, left out when the query names one. Grouping by task splits
// image builds by build and each workload's container cost among its runs
// by the time they ran, leaving idle container time on the workload's row
// and its network egress on a row of its own.
func (b *Billing) Costs(ctx context.Context, user uuid.UUID, q CostQuery) (apitypes.UsageCostPage, error) {
	if err := checkWindow(q.Start, q.End); err != nil {
		return apitypes.UsageCostPage{}, err
	}
	size := database.PageSize[int32](q.Limit)
	params := CostRowsParams{
		ByWorkload: q.GroupBy != apitypes.UsageCostGroupApp, ByTask: q.GroupBy == apitypes.UsageCostGroupTask,
		UserID: user, StartAt: q.Start, EndAt: q.End, PeriodSeconds: MeteringPeriod.Seconds(),
		WorkspaceID: q.Workspace, AppID: q.App, WorkloadID: q.Workload, RowLimit: size + 1,
	}
	if q.Category != nil {
		params.Category = string(*q.Category)
	}
	if q.Cursor != "" {
		var c costCursor
		if err := apitypes.DecodeCursor(q.Cursor, &c); err != nil {
			return apitypes.UsageCostPage{}, err
		}
		params.HasCursor, params.AfterCost, params.AfterWorkspace = true, c.Cost, c.Workspace
		params.AfterApp, params.AfterWorkload, params.AfterCategory, params.AfterStorage = c.App, c.Workload, c.Category, c.Storage
		params.AfterTask, params.AfterBuild = c.Task, c.Build
	}
	var rows []CostRowsRow
	var total int64
	err := pgx.BeginTxFunc(ctx, b.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		read := b.queries.WithTx(tx)
		err := read.BoundCostReads(ctx, BoundCostReadsParams{
			TimeoutMs: strconv.FormatInt(costReadTimeout.Milliseconds(), 10), ClientCheckMs: strconv.FormatInt(costClientCheck.Milliseconds(), 10),
		})
		if err != nil {
			return fmt.Errorf("bound the reads: %w", err)
		}
		if rows, err = read.CostRows(ctx, params); err != nil {
			return fmt.Errorf("rows: %w", err)
		}
		total, err = read.WindowCost(ctx, WindowCostParams{
			UserID: user, StartAt: q.Start, EndAt: q.End, WorkspaceID: q.Workspace, AppID: q.App, WorkloadID: q.Workload,
			Category: params.Category,
		})
		if err != nil {
			return fmt.Errorf("window total: %w", err)
		}
		return nil
	})
	if stopped, ok := errors.AsType[*pgconn.PgError](err); ok && stopped.Code == queryCanceled && ctx.Err() == nil {
		return apitypes.UsageCostPage{}, ErrCostWindowTooLarge
	}
	if err != nil {
		return apitypes.UsageCostPage{}, fmt.Errorf("read costs: %w", err)
	}
	page := apitypes.UsageCostPage{
		Start: q.Start, End: q.End, Currency: Currency, GroupBy: q.GroupBy, CostNanos: total, Rows: []apitypes.UsageCostRow{},
	}
	rows, more := database.Page(rows, size)
	if more {
		last := rows[len(rows)-1]
		page.NextCursor = new(apitypes.EncodeCursor(costCursor{
			Cost: last.CostNanos, Workspace: last.WorkspaceKey, App: last.AppKey, Workload: last.WorkloadKey,
			Task: last.TaskKey, Category: last.Category, Storage: last.StorageKey, Build: last.BuildKey,
		}))
	}
	for _, r := range rows {
		page.Rows = append(page.Rows, costRow(r))
	}
	return page, nil
}

func costRow(r CostRowsRow) apitypes.UsageCostRow {
	out := apitypes.UsageCostRow{CostNanos: r.CostNanos}
	if r.WorkspaceKey != uuid.Nil {
		id := r.WorkspaceKey
		out.WorkspaceId, out.WorkspaceName, out.WorkspaceDeleted = &id, r.WorkspaceName, &r.WorkspaceDeleted
	}
	if r.AppKey != uuid.Nil {
		id := r.AppKey
		out.AppId, out.AppName, out.AppDeleted = &id, r.AppName, &r.AppDeleted
	}
	if r.WorkloadKey != uuid.Nil {
		id := r.WorkloadKey
		out.WorkloadId, out.WorkloadDeleted = &id, &r.WorkloadDeleted
		out.WorkloadName, out.WorkloadKind = r.WorkloadName, r.WorkloadKind
	}
	if r.TaskKey != uuid.Nil {
		id := r.TaskKey
		out.TaskId = &id
	}
	switch r.Category {
	case categoryImageBuild:
		c := apitypes.UsageCostCategoryImageBuild
		out.Category = &c
		if r.BuildKey != uuid.Nil {
			id := r.BuildKey
			out.ImageBuildId, out.ImageId = &id, r.ImageID
		}
	case kindDisk:
		c := apitypes.UsageCostCategoryDisk
		out.Category = &c
		id := r.StorageKey
		out.DiskId, out.DiskName, out.DiskDeleted = &id, r.StorageName, &r.StorageDeleted
	case kindVolume:
		c := apitypes.UsageCostCategoryVolume
		out.Category = &c
		id := r.StorageKey
		out.VolumeId, out.VolumeName, out.VolumeDeleted = &id, r.StorageName, &r.StorageDeleted
	case categoryDatabase:
		c := apitypes.UsageCostCategoryDatabase
		out.Category = &c
		id := r.StorageKey
		out.DatabaseId, out.DatabaseName, out.DatabaseDeleted = &id, r.DatabaseName, &r.DatabaseDeleted
	case kindSeats:
		c := apitypes.UsageCostCategorySeats
		out.Category = &c
	case categoryNetwork:
		c := apitypes.UsageCostCategoryNetwork
		out.Category = &c
	case kindArtifacts:
		name, kind := "Artifacts", kindArtifacts
		out.WorkloadName, out.WorkloadKind = &name, &kind
	case "":
		if r.AppKey == uuid.Nil {
			c := apitypes.UsageCostCategoryUnattributed
			out.Category = &c
		}
	}
	compute := apitypes.BilledDimensionComputeRuntime
	if r.Seconds > 0 {
		out.Components = append(out.Components,
			apitypes.UsageCostComponent{Dimension: compute, Component: apitypes.UsageCostComponentKindContainerTime, Quantity: float32(r.Seconds), CostNanos: r.ContainerNanos},
			apitypes.UsageCostComponent{Dimension: compute, Component: apitypes.UsageCostComponentKindCpu, Quantity: float32(r.CoreSeconds), CostNanos: r.CpuNanos},
			apitypes.UsageCostComponent{Dimension: compute, Component: apitypes.UsageCostComponentKindMemory, Quantity: float32(r.GibSeconds), CostNanos: r.MemoryNanos},
		)
	}
	if r.CardSeconds > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Dimension: compute, Component: apitypes.UsageCostComponentKindGpu, Quantity: float32(r.CardSeconds), CostNanos: r.GpuNanos,
		})
	}
	if r.VolumeGibSeconds > 0 || r.VolumeNanos > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Dimension: apitypes.BilledDimensionVolumeStorage, Component: apitypes.UsageCostComponentKindVolumeStorage,
			Quantity: float32(r.VolumeGibSeconds), CostNanos: r.VolumeNanos,
		})
	}
	if r.DiskGibSeconds > 0 || r.DiskNanos > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Dimension: apitypes.BilledDimensionDisk, Component: apitypes.UsageCostComponentKindDisk,
			Quantity: float32(r.DiskGibSeconds), CostNanos: r.DiskNanos,
		})
	}
	if r.EgressGib > 0 || r.EgressNanos > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Dimension: apitypes.BilledDimensionNetworkEgress, Component: apitypes.UsageCostComponentKindEgress,
			Quantity: float32(r.EgressGib), CostNanos: r.EgressNanos,
		})
	}
	if r.SeatSeconds > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Dimension: apitypes.BilledDimensionSeats, Component: apitypes.UsageCostComponentKindSeats,
			Quantity: float32(r.SeatSeconds), CostNanos: r.SeatNanos,
		})
	}
	if out.Components == nil {
		out.Components = []apitypes.UsageCostComponent{}
	}
	return out
}

// CostSeries is the account's spend over [start, end) in whole buckets from
// start, every bucket present, and how much of it subscription credit
// covered.
func (b *Billing) CostSeries(ctx context.Context, user uuid.UUID, start, end time.Time, bucket apitypes.UsageCostBucket) (apitypes.UsageCostSeries, error) {
	if err := checkWindow(start, end); err != nil {
		return apitypes.UsageCostSeries{}, err
	}
	width := 24 * time.Hour
	if bucket == apitypes.Hour {
		width = time.Hour
	}
	count := int(arith.CeilDiv(end.Sub(start), width))
	if count > maxCostIntervals {
		return apitypes.UsageCostSeries{}, apitypes.Invalid(
			"a cost series holds at most %d intervals; this window is %d of them", maxCostIntervals, count)
	}
	rows, err := b.queries.CostBuckets(ctx, CostBucketsParams{UserID: user, StartAt: start, EndAt: end, WidthSeconds: width.Seconds()})
	if err != nil {
		return apitypes.UsageCostSeries{}, fmt.Errorf("read cost buckets: %w", err)
	}
	covered, err := b.queries.SubscriptionCovered(ctx, SubscriptionCoveredParams{UserID: user, StartAt: start, EndAt: end})
	if err != nil {
		return apitypes.UsageCostSeries{}, fmt.Errorf("read subscription coverage: %w", err)
	}
	costs := make(map[int32][]apitypes.UsageCostDimension, len(rows))
	for _, r := range rows {
		costs[r.Bucket] = append(costs[r.Bucket], apitypes.UsageCostDimension{Dimension: apitypes.BilledDimension(r.Dimension), CostNanos: r.CostNanos})
	}
	out := apitypes.UsageCostSeries{
		Start: start, End: end, Currency: Currency, Bucket: bucket, SubscriptionCreditNanos: covered,
		Intervals: make([]apitypes.UsageCostInterval, count),
	}
	for n := range count {
		from := start.Add(time.Duration(n) * width)
		interval := apitypes.UsageCostInterval{StartedAt: from, EndedAt: pick.Earlier(from.Add(width), end), Dimensions: []apitypes.UsageCostDimension{}}
		for _, d := range costs[int32(n)] {
			interval.CostNanos += d.CostNanos
			interval.Dimensions = append(interval.Dimensions, d)
		}
		out.CostNanos += interval.CostNanos
		out.Intervals[n] = interval
	}
	return out, nil
}
