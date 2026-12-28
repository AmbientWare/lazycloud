package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

type CostScope struct {
	Start, End time.Time
	Workspace  *uuid.UUID
	App        *uuid.UUID
	Workload   *uuid.UUID
	Section    *apitypes.UsageCostSection
	WithoutApp bool
}

type CostQuery struct {
	CostScope
	GroupBy apitypes.UsageCostGroup
	Cursor  string
	Limit   int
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

func (s CostScope) check() error {
	if !s.End.After(s.Start) {
		return apitypes.Invalid("a cost window must end after it starts")
	}
	if s.End.Sub(s.Start) > maxCostWindow {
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
	if err := q.check(); err != nil {
		return apitypes.UsageCostPage{}, err
	}
	size := database.PageSize[int32](q.Limit)
	params := CostRowsParams{
		ByWorkload: q.GroupBy != apitypes.UsageCostGroupApp, ByTask: q.GroupBy == apitypes.UsageCostGroupTask,
		UserID: user, StartAt: q.Start, EndAt: q.End, PeriodSeconds: MeteringPeriod.Seconds(),
		WorkspaceID: q.Workspace, AppID: q.App, WorkloadID: q.Workload, RowLimit: size + 1,
		Section: string(pick.Value(q.Section)), WithoutApp: q.WithoutApp,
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
			Section: params.Section, WithoutApp: params.WithoutApp,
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
	if r.Seconds > 0 {
		out.Components = append(out.Components,
			apitypes.UsageCostComponent{Component: apitypes.UsageCostComponentKindContainerTime, Quantity: float32(r.Seconds), CostNanos: r.ContainerNanos},
			apitypes.UsageCostComponent{Component: apitypes.UsageCostComponentKindCpu, Quantity: float32(r.CoreSeconds), CostNanos: r.CpuNanos},
			apitypes.UsageCostComponent{Component: apitypes.UsageCostComponentKindMemory, Quantity: float32(r.GibSeconds), CostNanos: r.MemoryNanos},
		)
	}
	if r.CardSeconds > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Component: apitypes.UsageCostComponentKindGpu, Quantity: float32(r.CardSeconds), CostNanos: r.GpuNanos,
		})
	}
	for _, stored := range []struct {
		kind       apitypes.UsageCostComponentKind
		gibSeconds float64
		nanos      int64
	}{
		{apitypes.UsageCostComponentKindVolumeStorage, r.VolumeGibSeconds, r.VolumeNanos},
		{apitypes.UsageCostComponentKindArtifacts, r.ArtifactGibSeconds, r.ArtifactNanos},
		{apitypes.UsageCostComponentKindBackup, r.BackupGibSeconds, r.BackupNanos},
	} {
		if stored.gibSeconds > 0 || stored.nanos > 0 {
			out.Components = append(out.Components, apitypes.UsageCostComponent{
				Component: stored.kind,
				Quantity:  float32(stored.gibSeconds), CostNanos: stored.nanos,
			})
		}
	}
	if r.DiskGibSeconds > 0 || r.DiskNanos > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Component: apitypes.UsageCostComponentKindDisk,
			Quantity:  float32(r.DiskGibSeconds), CostNanos: r.DiskNanos,
		})
	}
	if r.EgressGib > 0 || r.EgressNanos > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Component: apitypes.UsageCostComponentKindEgress,
			Quantity:  float32(r.EgressGib), CostNanos: r.EgressNanos,
		})
	}
	if r.SeatSeconds > 0 {
		out.Components = append(out.Components, apitypes.UsageCostComponent{
			Component: apitypes.UsageCostComponentKindSeats,
			Quantity:  float32(r.SeatSeconds), CostNanos: r.SeatNanos,
		})
	}
	if out.Components == nil {
		out.Components = []apitypes.UsageCostComponent{}
	}
	return out
}

func (b *Billing) CostSeries(ctx context.Context, user uuid.UUID, scope CostScope, bucket apitypes.UsageCostBucket) (apitypes.UsageCostSeries, error) {
	if err := scope.check(); err != nil {
		return apitypes.UsageCostSeries{}, err
	}
	width := 24 * time.Hour
	if bucket == apitypes.Hour {
		width = time.Hour
	}
	count := int(arith.CeilDiv(scope.End.Sub(scope.Start), width))
	if count > maxCostIntervals {
		return apitypes.UsageCostSeries{}, apitypes.Invalid(
			"a cost series holds at most %d intervals; this window is %d of them", maxCostIntervals, count)
	}
	rows, err := b.queries.CostBuckets(ctx, CostBucketsParams{
		UserID: user, StartAt: scope.Start, EndAt: scope.End, WidthSeconds: width.Seconds(),
		WorkspaceID: scope.Workspace, AppID: scope.App, WorkloadID: scope.Workload,
		Section: string(pick.Value(scope.Section)), WithoutApp: scope.WithoutApp,
	})
	if err != nil {
		return apitypes.UsageCostSeries{}, fmt.Errorf("read cost buckets: %w", err)
	}
	covered, err := b.queries.SubscriptionCovered(ctx, SubscriptionCoveredParams{UserID: user, StartAt: scope.Start, EndAt: scope.End})
	if err != nil {
		return apitypes.UsageCostSeries{}, fmt.Errorf("read subscription coverage: %w", err)
	}
	out := apitypes.UsageCostSeries{
		Start: scope.Start, End: scope.End, Currency: Currency, Bucket: bucket, SubscriptionCreditNanos: covered,
		Sections: []apitypes.UsageCostSectionTotal{}, Intervals: make([]apitypes.UsageCostInterval, count),
	}
	for n := range out.Intervals {
		from := scope.Start.Add(time.Duration(n) * width)
		out.Intervals[n] = apitypes.UsageCostInterval{
			StartedAt: from, EndedAt: pick.Earlier(from.Add(width), scope.End), Components: []apitypes.UsageCostIntervalComponent{},
		}
	}
	for _, r := range rows {
		interval, section := &out.Intervals[r.Bucket], apitypes.UsageCostSection(r.Section)
		at := slices.IndexFunc(out.Sections, func(t apitypes.UsageCostSectionTotal) bool { return t.Section == section })
		if at < 0 {
			at = len(out.Sections)
			out.Sections = append(out.Sections, apitypes.UsageCostSectionTotal{Section: section})
		}
		out.CostNanos += r.CostNanos
		interval.CostNanos += r.CostNanos
		out.Sections[at].CostNanos += r.CostNanos
		for _, part := range r.components() {
			at := slices.IndexFunc(interval.Components, func(c apitypes.UsageCostIntervalComponent) bool { return c.Component == part.Component })
			switch {
			case part.CostNanos == 0:
			case at < 0:
				interval.Components = append(interval.Components, part)
			default:
				interval.Components[at].CostNanos += part.CostNanos
			}
		}
	}
	return out, nil
}

func (r CostBucketsRow) components() []apitypes.UsageCostIntervalComponent {
	stored := apitypes.UsageCostComponentKindDisk
	switch r.SourceKind {
	case kindVolume:
		stored = apitypes.UsageCostComponentKindVolumeStorage
	case kindArtifacts:
		stored = apitypes.UsageCostComponentKindArtifacts
	case kindDatabaseBackup:
		stored = apitypes.UsageCostComponentKindBackup
	}
	return []apitypes.UsageCostIntervalComponent{
		{Component: apitypes.UsageCostComponentKindContainerTime, CostNanos: r.ContainerNanos},
		{Component: apitypes.UsageCostComponentKindCpu, CostNanos: r.CpuNanos},
		{Component: apitypes.UsageCostComponentKindMemory, CostNanos: r.MemoryNanos},
		{Component: apitypes.UsageCostComponentKindGpu, CostNanos: r.GpuNanos},
		{Component: stored, CostNanos: r.StorageNanos},
		{Component: apitypes.UsageCostComponentKindEgress, CostNanos: r.EgressNanos},
		{Component: apitypes.UsageCostComponentKindSeats, CostNanos: r.SeatNanos},
	}
}
