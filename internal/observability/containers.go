package observability

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	sampleStep = 5 * time.Second
	minuteStep = time.Minute
	maxPoints  = 1000
)

// MetricsQuery is an optional range and step.
type MetricsQuery struct {
	Start, End *time.Time
	Step       *time.Duration
}

// ContainerMetrics returns the container's use per step. The range
// defaults to the container's last hour of life. A step under a minute
// reads samples, which exist only for the last hour; longer steps read
// minute points and the samples not yet folded into them.
func (o *Observability) ContainerMetrics(ctx context.Context, ws identity.WorkspaceID, id execution.ContainerID, q MetricsQuery) (apitypes.ContainerMetrics, error) {
	scope, err := o.queries.ContainerMetricsScope(ctx, ContainerMetricsScopeParams{ID: uuid.UUID(id), WorkspaceID: uuid.UUID(ws)})
	if errors.Is(err, pgx.ErrNoRows) {
		return apitypes.ContainerMetrics{}, apitypes.Missing(ErrNotFound, "container %s", id)
	}
	if err != nil {
		return apitypes.ContainerMetrics{}, fmt.Errorf("read container: %w", err)
	}
	end := scope.ObservedAt
	if scope.StoppedAt != nil {
		end = scope.StoppedAt.Add(sampleStep)
	}
	if q.End != nil {
		end = *q.End
	}
	start := end.Add(-time.Hour)
	if start.Before(scope.CreatedAt) {
		start = scope.CreatedAt
	}
	if q.Start != nil {
		start = *q.Start
	}
	if !start.Before(end) {
		return apitypes.ContainerMetrics{}, fmt.Errorf("%w: start must be before end", ErrInvalidRange)
	}
	if end.Sub(start) > minuteRetention {
		return apitypes.ContainerMetrics{}, fmt.Errorf("%w: metrics are kept 7 days", ErrInvalidRange)
	}
	step := pickStep(start, end, q.Step, scope.ObservedAt)

	var points []pointRow
	samples := func(start, end time.Time) error {
		rows, err := o.queries.SamplePoints(ctx, SamplePointsParams{
			Step: interval(step), ContainerID: uuid.UUID(id), StartAt: start, EndAt: end,
		})
		if err != nil {
			return fmt.Errorf("read samples: %w", err)
		}
		for _, r := range rows {
			points = append(points, pointRow(r))
		}
		return nil
	}
	if step < minuteStep {
		if err := samples(start, end); err != nil {
			return apitypes.ContainerMetrics{}, err
		}
	} else {
		folded := scope.RolledThrough
		if folded.After(start) {
			rows, err := o.queries.MinutePoints(ctx, MinutePointsParams{
				Step: interval(step), ContainerID: uuid.UUID(id), StartAt: start, EndAt: pick.Earlier(end, folded),
			})
			if err != nil {
				return apitypes.ContainerMetrics{}, fmt.Errorf("read minute points: %w", err)
			}
			for _, r := range rows {
				points = append(points, pointRow(r))
			}
		}
		if end.After(folded) {
			if err := samples(pick.Later(start, folded), end); err != nil {
				return apitypes.ContainerMetrics{}, err
			}
		}
		points = mergeSplitBuckets(points)
	}
	out := apitypes.ContainerMetrics{
		ContainerId: uuid.UUID(id), CpuTotalMillis: int64(scope.CpuMillis), MemoryTotalBytes: scope.MemoryBytes,
		StepSeconds: int(step / time.Second), Points: make([]apitypes.ContainerMetricPoint, 0, len(points)),
	}
	for _, p := range points {
		out.Points = append(out.Points, p.out())
	}
	return out, nil
}

func pickStep(start, end time.Time, requested *time.Duration, now time.Time) time.Duration {
	step := sampleStep
	if requested != nil {
		step = *requested
	}
	if fit := end.Sub(start) / maxPoints; step < fit {
		step = fit
	}
	if step < minuteStep && start.Before(now.Add(-sampleRetention)) {
		step = minuteStep
	}
	unit := sampleStep
	if step >= minuteStep {
		unit = minuteStep
	}
	if r := step % unit; r != 0 {
		step += unit - r
	}
	return step
}

type pointRow struct {
	Bucket              time.Time
	IntervalMs          int64
	CpuUsageUsec        int64
	MemoryRssBytes      int64
	MemorySwapBytes     int64
	NetworkRxBytes      int64
	NetworkTxBytes      int64
	DiskReadBytes       int64
	DiskWriteBytes      int64
	GpuSamples          int32
	GpuUtilizationPct   float64
	GpuMemoryUsedBytes  int64
	GpuMemoryTotalBytes int64
	GpuType             string
}

func mergeSplitBuckets(points []pointRow) []pointRow {
	sort.SliceStable(points, func(i, j int) bool { return points[i].Bucket.Before(points[j].Bucket) })
	var out []pointRow
	for _, p := range points {
		if n := len(out); n > 0 && out[n-1].Bucket.Equal(p.Bucket) {
			last := &out[n-1]
			if total := last.GpuSamples + p.GpuSamples; total > 0 {
				last.GpuUtilizationPct = (last.GpuUtilizationPct*float64(last.GpuSamples) + p.GpuUtilizationPct*float64(p.GpuSamples)) / float64(total)
				last.GpuSamples = total
			}
			last.IntervalMs += p.IntervalMs
			last.CpuUsageUsec += p.CpuUsageUsec
			last.MemoryRssBytes = max(last.MemoryRssBytes, p.MemoryRssBytes)
			last.MemorySwapBytes = max(last.MemorySwapBytes, p.MemorySwapBytes)
			last.NetworkRxBytes += p.NetworkRxBytes
			last.NetworkTxBytes += p.NetworkTxBytes
			last.DiskReadBytes += p.DiskReadBytes
			last.DiskWriteBytes += p.DiskWriteBytes
			last.GpuMemoryUsedBytes = max(last.GpuMemoryUsedBytes, p.GpuMemoryUsedBytes)
			last.GpuMemoryTotalBytes = max(last.GpuMemoryTotalBytes, p.GpuMemoryTotalBytes)
			if last.GpuType == "" {
				last.GpuType = p.GpuType
			}
			continue
		}
		out = append(out, p)
	}
	return out
}

func (p pointRow) out() apitypes.ContainerMetricPoint {
	out := apitypes.ContainerMetricPoint{
		Timestamp: p.Bucket, IntervalMs: p.IntervalMs,
		MemoryRssBytes: p.MemoryRssBytes, MemorySwapBytes: p.MemorySwapBytes,
		NetworkRecvBytes: p.NetworkRxBytes, NetworkSentBytes: p.NetworkTxBytes,
		DiskReadBytes: p.DiskReadBytes, DiskWriteBytes: p.DiskWriteBytes,
	}
	if p.IntervalMs > 0 {
		out.CpuMillis = float64(p.CpuUsageUsec) / float64(p.IntervalMs)
	}
	if p.GpuSamples > 0 {
		util, used, total, kind := p.GpuUtilizationPct, p.GpuMemoryUsedBytes, p.GpuMemoryTotalBytes, p.GpuType
		out.GpuUtilizationPct, out.GpuMemoryUsedBytes, out.GpuMemoryTotalBytes, out.GpuType = &util, &used, &total, &kind
	}
	return out
}

// egressStep is the period egress is counted in.
const egressStep = 15 * time.Minute

// WorkloadMetrics returns what all the workload's containers used together
// per step. It ends at the last whole minute whose samples have arrived, so
// the newest point is never an average over missing samples.
func (o *Observability) WorkloadMetrics(ctx context.Context, ws identity.WorkspaceID, workload uuid.UUID, q RangeQuery) (apitypes.WorkloadMetrics, error) {
	if err := o.workloadInWorkspace(ctx, ws, workload); err != nil {
		return apitypes.WorkloadMetrics{}, err
	}
	width := q.width()
	now := time.Now()
	settled := floorEpoch(now.Add(-2*sampleStep), minuteStep)
	end := settled
	if q.End != nil {
		end = pick.Earlier(floorEpoch(*q.End, minuteStep), settled)
	}
	start := end.Add(-24 * time.Hour)
	if q.Start != nil {
		start = *q.Start
	}
	s, err := alignedSpan(&start, &end, width, 0, now)
	if err != nil {
		return apitypes.WorkloadMetrics{}, err
	}
	if end.Sub(start) > minuteRetention {
		return apitypes.WorkloadMetrics{}, fmt.Errorf("%w: metrics are kept 7 days", ErrInvalidRange)
	}
	rows, err := o.queries.WorkloadMetricPoints(ctx, WorkloadMetricPointsParams{
		Step: s.interval(), WorkloadID: &workload, StartAt: s.start, EndAt: end,
	})
	if err != nil {
		return apitypes.WorkloadMetrics{}, fmt.Errorf("read workload metrics: %w", err)
	}
	used := make(map[time.Time]WorkloadMetricPointsRow, len(rows))
	for _, r := range rows {
		used[r.Bucket.UTC()] = r
	}
	out := apitypes.WorkloadMetrics{
		WorkloadId: workload, StepSeconds: int(width / time.Second), Start: s.start, End: end.UTC(),
		Points: make([]apitypes.WorkloadMetricPoint, 0, len(used)),
	}
	for _, bucket := range s.buckets() {
		length := pick.Earlier(bucket.Add(width), end).Sub(bucket)
		out.Points = append(out.Points, used[bucket].out(bucket, float64(length.Milliseconds())))
	}
	if out.Egress, err = o.workloadEgress(ctx, workload, start, q.End, width, now); err != nil {
		return apitypes.WorkloadMetrics{}, err
	}
	return out, nil
}

func (r WorkloadMetricPointsRow) out(bucket time.Time, lengthMs float64) apitypes.WorkloadMetricPoint {
	out := apitypes.WorkloadMetricPoint{
		Timestamp: bucket, Containers: r.ContainerMs / lengthMs,
		CpuMillis: r.CpuUsageUsec / lengthMs, CpuTotalMillis: r.CpuTotalMillisMs / lengthMs,
		MemoryRssBytes: int64(r.MemoryRssByteMs / lengthMs), MemoryTotalBytes: int64(r.MemoryTotalByteMs / lengthMs),
	}
	if r.GpuPoints > 0 {
		used, total := int64(r.GpuMemoryUsedByteMs/lengthMs), int64(r.GpuMemoryTotalByteMs/lengthMs)
		out.GpuMemoryUsedBytes, out.GpuMemoryTotalBytes = &used, &total
	}
	return out
}

func (o *Observability) workloadEgress(ctx context.Context, workload uuid.UUID, start time.Time, end *time.Time, width time.Duration, now time.Time) (apitypes.WorkloadEgress, error) {
	step := arith.CeilDiv(width, egressStep) * egressStep
	s, err := alignedSpan(&start, end, step, 0, now)
	if err != nil {
		return apitypes.WorkloadEgress{}, err
	}
	rows, err := o.queries.WorkloadEgress(ctx, WorkloadEgressParams{Step: s.interval(), WorkloadID: workload, StartAt: s.start, EndAt: s.end})
	if err != nil {
		return apitypes.WorkloadEgress{}, fmt.Errorf("read workload egress: %w", err)
	}
	sent := make(map[time.Time]int64, len(rows))
	for _, r := range rows {
		sent[r.Bucket.UTC()] = r.Bytes
	}
	out := apitypes.WorkloadEgress{StepSeconds: int(step / time.Second)}
	for _, bucket := range s.buckets() {
		out.Points = append(out.Points, apitypes.WorkloadEgressPoint{Timestamp: bucket, Bytes: sent[bucket]})
	}
	return out, nil
}

// StartupStageKind names a stage of a container's start.
type StartupStageKind string

const (
	StageImage   StartupStageKind = "image"
	StageSource  StartupStageKind = "source"
	StageCreate  StartupStageKind = "create"
	StageRuntime StartupStageKind = "runtime"
	// StageDisk is leasing and restoring the container's disks.
	StageDisk StartupStageKind = "disk"
	// StageConversion is the server holding the start until its image is
	// converted, from the container's assignment until the start is sent or
	// fails. The server stores it; hosts report the others.
	StageConversion StartupStageKind = "conversion"
)

// StartupStage is how long one stage took.
type StartupStage struct {
	Kind       StartupStageKind
	StartedAt  time.Time
	FinishedAt time.Time
	Cached     bool
}

// RecordStartup stores stages of container's start on host. Only a
// container assigned to host counts, and a stage already stored stays, so
// reports may restate stages freely; the conversion stage keeps its latest
// end.
func (o *Observability) RecordStartup(ctx context.Context, host compute.HostID, container execution.ContainerID, stages []StartupStage) error {
	if len(stages) == 0 {
		return nil
	}
	hostID := uuid.UUID(host)
	p := InsertStartupStagesParams{ContainerID: uuid.UUID(container), HostID: &hostID}
	for _, s := range stages {
		p.Stages = append(p.Stages, string(s.Kind))
		p.StartedAt = append(p.StartedAt, s.StartedAt)
		p.FinishedAt = append(p.FinishedAt, s.FinishedAt)
		p.Cached = append(p.Cached, s.Cached)
	}
	if err := o.queries.InsertStartupStages(ctx, p); err != nil {
		return fmt.Errorf("record startup stages: %w", err)
	}
	return nil
}

// ExtendConversion moves the end of container's stored conversion stage to
// ended, as when a start that waited in an earlier session is sent.
func (o *Observability) ExtendConversion(ctx context.Context, host compute.HostID, container execution.ContainerID, ended time.Time) error {
	hostID := uuid.UUID(host)
	err := o.queries.ExtendConversionStage(ctx, ExtendConversionStageParams{ContainerID: uuid.UUID(container), HostID: &hostID, FinishedAt: ended})
	if err != nil {
		return fmt.Errorf("extend the conversion stage: %w", err)
	}
	return nil
}

const maxLifecycles = 200

// ContainerLifecycles returns the lifecycles of the listed function
// containers in ws, in id order; others are left out.
func (o *Observability) ContainerLifecycles(ctx context.Context, ws identity.WorkspaceID, ids []execution.ContainerID) ([]apitypes.ContainerLifecycle, error) {
	if len(ids) > maxLifecycles {
		return nil, fmt.Errorf("%w: at most %d containers", ErrInvalidRange, maxLifecycles)
	}
	rows, err := o.queries.ContainerLifecycles(ctx, ContainerLifecyclesParams{WorkspaceID: uuid.UUID(ws), Ids: database.IDs[uuid.UUID](ids)})
	if err != nil {
		return nil, fmt.Errorf("read containers: %w", err)
	}
	if len(rows) == 0 {
		return []apitypes.ContainerLifecycle{}, nil
	}
	found := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		found[i] = r.ID
	}
	stageRows, err := o.queries.StartupStages(ctx, found)
	if err != nil {
		return nil, fmt.Errorf("read startup stages: %w", err)
	}
	stages := map[uuid.UUID][]ContainerStartupStage{}
	for _, s := range stageRows {
		stages[s.ContainerID] = append(stages[s.ContainerID], s)
	}
	out := make([]apitypes.ContainerLifecycle, len(rows))
	for i, r := range rows {
		out[i] = lifecycleOut(r, stages[r.ID])
	}
	return out, nil
}

func lifecycleOut(r ContainerLifecyclesRow, reported []ContainerStartupStage) apitypes.ContainerLifecycle {
	out := apitypes.ContainerLifecycle{
		ContainerId: r.ID, App: &r.AppName, Name: &r.FunctionName,
		State: apitypes.ContainerState(r.State), ExitMessage: r.ExitMessage, Machine: r.HostName,
		CreatedAt: r.CreatedAt, AssignedAt: r.AssignedAt, ReadyAt: r.ReadyAt, StoppedAt: r.StoppedAt,
		Stages: []apitypes.LifecycleStage{},
	}
	if r.StopReason != nil {
		reason := apitypes.StopReason(*r.StopReason)
		out.StopReason = &reason
	}
	stage := func(kind apitypes.LifecycleStageKind, started time.Time, finished *time.Time) apitypes.LifecycleStage {
		until := r.ObservedAt
		if finished != nil {
			until = *finished
		}
		ms := until.Sub(started).Milliseconds()
		return apitypes.LifecycleStage{Stage: kind, StartedAt: started, FinishedAt: finished, DurationMs: &ms}
	}
	placed := r.AssignedAt
	if placed == nil {
		placed = r.StoppedAt
	}
	out.Stages = append(out.Stages, stage(apitypes.LifecycleStageKindPlacement, r.CreatedAt, placed))
	for _, s := range reported {
		finished := s.FinishedAt
		st := stage(apitypes.LifecycleStageKind(s.Stage), s.StartedAt, &finished)
		if s.Stage == string(StageImage) {
			cached := s.Cached
			st.Cached = &cached
		}
		out.Stages = append(out.Stages, st)
	}
	if r.DrainStartedAt != nil {
		out.Stages = append(out.Stages, stage(apitypes.LifecycleStageKindDraining, *r.DrainStartedAt, r.StoppedAt))
	}
	sort.SliceStable(out.Stages, func(i, j int) bool { return out.Stages[i].StartedAt.Before(out.Stages[j].StartedAt) })
	return out
}
