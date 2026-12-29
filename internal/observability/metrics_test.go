package observability_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/observability"
)

func sample(host compute.HostID, container execution.ContainerID, at time.Time, cpuUsec, rss uint64) observability.MetricSample {
	return observability.MetricSample{
		Host: host, Container: container, ReceivedAt: at, IntervalMs: 5000,
		CPUUsageUsec: cpuUsec, MemoryRSS: rss, NetworkRx: 100, NetworkTx: 50, DiskRead: 10, DiskWrite: 20,
	}
}

func TestMetricSamplesComeOnlyFromTheAssignedHost(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `{}`)
	host, container := f.placedContainer(f.release)
	stranger, _ := f.placedContainer(f.release)
	now := time.Now()
	dbtest.Exec(t, f.pool, "update containers set created_at = $1 where id = $2", now.Add(-time.Minute), uuid.UUID(container))
	stored, err := f.obs.StoreSamples(t.Context(), []observability.MetricSample{
		sample(host, container, now.Add(-10*time.Second), 2_500_000, 64<<20),
		sample(host, container, now.Add(-5*time.Second), 5_000_000, 96<<20),
		sample(stranger, container, now, 9_000_000, 1<<30),
	})
	if err != nil || stored != 2 {
		t.Fatalf("stored %d: %v", stored, err)
	}
	metrics, err := f.obs.ContainerMetrics(t.Context(), f.workspace, container, observability.MetricsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if metrics.StepSeconds != 5 || metrics.CpuTotalMillis != 1000 || metrics.MemoryTotalBytes != 1<<28 || len(metrics.Points) != 2 {
		t.Fatalf("metrics %+v", metrics)
	}
	if p := metrics.Points[1]; p.CpuMillis != 1000 || p.MemoryRssBytes != 96<<20 || p.NetworkRecvBytes != 100 || p.GpuUtilizationPct != nil {
		t.Fatalf("second point %+v", p)
	}
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", now.Add(time.Minute))
	if late, err := f.obs.StoreSamples(t.Context(), []observability.MetricSample{sample(host, container, now, 1, 1)}); err != nil || late != 0 {
		t.Fatalf("late sample stored %d: %v", late, err)
	}
	if _, err := f.obs.ContainerMetrics(t.Context(), f.workspace, execution.ContainerID(uuid.New()), observability.MetricsQuery{}); !errors.Is(err, observability.ErrNotFound) {
		t.Fatalf("unknown container: %v", err)
	}
}

func TestRollupFoldsMinutesAndKeepsWhatIsNotFolded(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `{}`)
	host, container := f.placedContainer(f.release)
	minute := time.Now().Truncate(time.Minute).Add(-30 * time.Minute)
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", minute)
	var samples []observability.MetricSample
	for i := range 240 {
		samples = append(samples, sample(host, container, minute.Add(time.Duration(i)*5*time.Second), 1_000_000, uint64(i)<<20))
	}
	samples = append(samples, sample(host, container, time.Now(), 4_000_000, 1<<20))
	if _, err := f.obs.StoreSamples(t.Context(), samples); err != nil {
		t.Fatal(err)
	}

	var folded int64
	for pass := 0; ; pass++ {
		r, err := f.obs.RollUp(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if r.DeletedSamples != 0 {
			t.Fatalf("pass %d deleted samples inside the retention window: %+v", pass, r)
		}
		folded += r.Folded
		if !r.Behind {
			break
		}
		if pass > len(samples) {
			t.Fatal("the rollup never caught up")
		}
	}
	if folded != 20 {
		t.Fatalf("folded %d minutes, want the 20 that hold samples", folded)
	}

	step := time.Minute
	start := minute
	metrics, err := f.obs.ContainerMetrics(t.Context(), f.workspace, container, observability.MetricsQuery{Start: &start, Step: &step})
	if err != nil {
		t.Fatal(err)
	}
	if metrics.StepSeconds != 60 || len(metrics.Points) != 21 {
		t.Fatalf("%d minute points, step %d", len(metrics.Points), metrics.StepSeconds)
	}
	for i, p := range metrics.Points[:20] {
		if p.IntervalMs != 60_000 || p.CpuMillis != 200 || p.MemoryRssBytes != int64(12*i+11)<<20 || p.NetworkRecvBytes != 1200 {
			t.Fatalf("minute %d: %+v", i, p)
		}
	}

	dbtest.Exec(t, f.pool, "update container_metric_samples set sampled_at = sampled_at - interval '2 hours'")
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", minute.Add(-2*time.Hour+5*time.Minute))
	pruned, err := f.obs.RollUp(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var rolledThrough time.Time
	var unfolded, left int
	if err := f.pool.QueryRow(t.Context(), `select r.rolled_through, count(s.*) filter (where s.sampled_at < r.rolled_through), count(s.*)
from container_metric_rollup r left join container_metric_samples s on true group by 1`).Scan(&rolledThrough, &unfolded, &left); err != nil {
		t.Fatal(err)
	}
	kept := 0
	for _, s := range samples {
		if !s.ReceivedAt.Add(-2 * time.Hour).Before(rolledThrough) {
			kept++
		}
	}
	if pruned.DeletedSamples == 0 || unfolded != 0 || left != kept {
		t.Fatalf("retention %+v: %d samples left, %d of them folded, want the %d not yet folded", pruned, left, unfolded, kept)
	}
}

func TestLifecycleCombinesTransitionsAndHostStages(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `{}`)
	host, container := f.placedContainer(f.release)
	stranger, _ := f.placedContainer(f.release)
	assigned := time.Now().Add(-3 * time.Second)
	dbtest.Exec(t, f.pool, "update containers set created_at = $1, assigned_at = $2 where id = $3",
		assigned.Add(-time.Second), assigned, uuid.UUID(container))
	stages := []observability.StartupStage{
		{Kind: observability.StageImage, StartedAt: assigned, FinishedAt: assigned.Add(time.Second), Cached: true},
		{Kind: observability.StageSource, StartedAt: assigned.Add(time.Second), FinishedAt: assigned.Add(1500 * time.Millisecond)},
	}
	if err := f.obs.RecordStartup(t.Context(), stranger, container, stages); err != nil {
		t.Fatal(err)
	}
	if err := f.obs.RecordStartup(t.Context(), host, container, stages[:1]); err != nil {
		t.Fatal(err)
	}
	restated := append([]observability.StartupStage{{Kind: observability.StageImage, StartedAt: assigned, FinishedAt: assigned.Add(time.Hour)}}, stages[1:]...)
	if err := f.obs.RecordStartup(t.Context(), host, container, restated); err != nil {
		t.Fatal(err)
	}
	if _, err := f.exec.StopContainer(t.Context(), execution.CallerUser, f.workspace, container); err != nil {
		t.Fatal(err)
	}

	lifecycles, err := f.obs.ContainerLifecycles(t.Context(), f.workspace, []execution.ContainerID{container})
	if err != nil || len(lifecycles) != 1 {
		t.Fatalf("lifecycles %+v %v", lifecycles, err)
	}
	lifecycle := lifecycles[0]
	var got []apitypes.LifecycleStageKind
	for _, s := range lifecycle.Stages {
		got = append(got, s.Stage)
	}
	want := []apitypes.LifecycleStageKind{
		apitypes.LifecycleStageKindPlacement, apitypes.LifecycleStageKindImage,
		apitypes.LifecycleStageKindSource, apitypes.LifecycleStageKindDraining,
	}
	if len(got) != len(want) {
		t.Fatalf("stages %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stages %v", got)
		}
	}
	image := lifecycle.Stages[1]
	if *image.DurationMs != 1000 || image.Cached == nil || !*image.Cached || *lifecycle.Stages[0].DurationMs != 1000 {
		t.Fatalf("image stage %+v, placement %+v", image, lifecycle.Stages[0])
	}
	if draining := lifecycle.Stages[3]; draining.FinishedAt != nil || lifecycle.State != apitypes.ContainerStateDraining {
		t.Fatalf("draining lifecycle %+v", lifecycle)
	}
	otherWS, _, _, _ := f.addFunction("other", "reports", "summarize", `{}`)
	if other, err := f.obs.ContainerLifecycles(t.Context(), otherWS, []execution.ContainerID{container}); err != nil || len(other) != 0 {
		t.Fatalf("another workspace read the lifecycle: %+v %v", other, err)
	}
}

func TestWorkloadMetricsAddUpEveryContainerThatRan(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `{}`)
	step := 10 * time.Minute
	bucket := time.Now().Add(-30 * time.Minute).Truncate(step)
	folded := bucket.Add(2 * time.Minute)
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", bucket)
	hostA, a := f.placedContainer(f.release)
	hostB, b := f.placedContainer(f.release)
	_, _, _, other := f.addFunction("acme", "billing", "charge", `{}`)
	hostC, c := f.placedContainer(other)
	dbtest.Exec(t, f.pool, "update containers set created_at = $1", bucket)
	dbtest.Exec(t, f.pool, "update containers set stopped_at = $1, state = 'stopped' where id = $2", bucket.Add(step/2), uuid.UUID(b))
	var samples []observability.MetricSample
	for at := bucket; at.Before(bucket.Add(step)); at = at.Add(5 * time.Second) {
		samples = append(samples, sample(hostA, a, at, 2_500_000, 100<<20), sample(hostC, c, at, 5_000_000, 1<<30))
		if at.Before(bucket.Add(step / 2)) {
			samples = append(samples, sample(hostB, b, at, 5_000_000, 60<<20))
		}
	}
	if _, err := f.obs.StoreSamples(t.Context(), samples); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, f.pool, `
insert into container_metric_minutes (container_id, minute, samples, interval_ms, cpu_usage_usec, memory_rss_bytes, memory_swap_bytes,
    network_rx_bytes, network_tx_bytes, disk_read_bytes, disk_write_bytes)
select container_id, date_trunc('minute', sampled_at), count(*), sum(interval_ms), sum(cpu_usage_usec), max(memory_rss_bytes), 0, 0, 0, 0, 0
from container_metric_samples where sampled_at < $1 group by 1, 2`, folded)
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", folded)
	quarter := bucket.Truncate(billing.MeteringPeriod)
	priced := quarter.Add(-billing.MeteringPeriod)
	dbtest.Exec(t, f.pool, `
insert into ledger_entries (source_kind, source_id, started_at, ended_at, user_id, workspace_id, app_id, workload_id, billing_owner, rate_class,
    gpu_count, cpu_millis, memory_bytes, pricing_version, container_nanos, cpu_nanos, memory_nanos, gpu_nanos, egress_bytes)
select 'egress', $1::uuid, $2::timestamptz, $3::timestamptz, m.user_id, m.workspace_id, $4, $1, 'platform_fleet', 'auto', 0, 0, 0, 'test', 0, 0, 0, 0, 300
from workspace_members m where m.workspace_id = $5 and m.role = 'owner'`, f.workload, priced, quarter, f.app, uuid.UUID(f.workspace))
	sent := billing.Egress{Workspace: uuid.UUID(f.workspace), App: f.app, Workload: f.workload, At: quarter}
	if err := billing.RecordEgress(t.Context(), f.pool, map[billing.Egress]int64{sent: 700}); err != nil {
		t.Fatal(err)
	}

	start, end := bucket, bucket.Add(2*step)
	q := observability.RangeQuery{Start: &start, End: &end, Width: step}
	metrics, err := f.obs.WorkloadMetrics(t.Context(), f.workspace, f.workload, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics.Points) != 2 {
		t.Fatalf("points %+v, want one per step", metrics.Points)
	}
	if p := metrics.Points[0]; p.Containers != 1.5 || p.CpuMillis != 1000 || p.CpuTotalMillis != 1500 ||
		p.MemoryRssBytes != 130<<20 || p.MemoryTotalBytes != 3<<27 {
		t.Fatalf("a step one container ran through and another half of: %+v", p)
	}
	if p := metrics.Points[1]; p.Containers != 0 || p.CpuTotalMillis != 0 || p.GpuMemoryTotalBytes != nil {
		t.Fatalf("a step nothing ran in: %+v", p)
	}
	billed, err := f.obs.WorkloadMetrics(t.Context(), f.workspace, f.workload, observability.RangeQuery{Start: &priced, End: &end, Width: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if e := billed.Egress; e.StepSeconds != 900 || len(e.Points) < 2 || e.Points[0].Bytes != 300 || e.Points[1].Bytes != 700 {
		t.Fatalf("egress %+v, want the priced quarter's 300 bytes, then the open one's 700", e)
	}
	uneven, err := f.obs.WorkloadMetrics(t.Context(), f.workspace, f.workload, observability.RangeQuery{Start: &start, End: &end, Width: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if p := uneven.Points[0]; uneven.StepSeconds != 120 || p.Containers != 2 || p.CpuMillis != 1500 {
		t.Fatalf("a step of a minute and a half: %d s, %+v; want two whole minutes", uneven.StepSeconds, p)
	}
	outsider, _, _, _ := f.addFunction("rival", "reports", "summarize", `{}`)
	if _, err := f.obs.WorkloadMetrics(t.Context(), outsider, f.workload, q); !errors.Is(err, observability.ErrNotFound) {
		t.Fatalf("another workspace's workload: %v", err)
	}
}
