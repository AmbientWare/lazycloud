package billing

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// Grouping by task gives each run the share of its container's cost that it
// ran for, so the usage page can open it; the time no run used stays with
// the workload, and the rows still add up to the window's total.
func TestCostsByTaskSplitContainerTimeAmongItsRuns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	stopped := base.Add(15 * time.Minute)
	host := f.host(time.Now())
	c := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: base, stopped: &stopped, cpuMillis: 1000, memoryBytes: 1 << 30})
	// Two runs of five minutes each, one after the other; the last five
	// minutes the container waits warm.
	var first, second uuid.UUID
	for n, task := range []*uuid.UUID{&first, &second} {
		start := base.Add(time.Duration(n) * 5 * time.Minute)
		if err := f.pool.QueryRow(t.Context(), `
with t as (insert into tasks (workspace_id, workload_id, release_id, status, max_attempts, finished_at)
           select $1, workload_id, id, 'succeeded', 1, $3 from releases where id = $2 returning id)
insert into attempts (task_id, number, container_id, state, started_at, deadline_at, finished_at)
select t.id, 1, $4, 'succeeded', $5, $3, $3 from t returning task_id`,
			ws, rel.id, start.Add(5*time.Minute), c, start).Scan(task); err != nil {
			t.Fatal(err)
		}
	}
	f.meter()

	// The usage page asks for one workload's runs when its row opens.
	query := CostQuery{CostScope: CostScope{Start: base, End: base.Add(time.Hour), App: &rel.app, Workload: &rel.workload}, GroupBy: apitypes.UsageCostGroupTask, Limit: 1}
	var rows []apitypes.UsageCostRow
	var total int64
	for next := new(""); next != nil && len(rows) <= 3; {
		query.Cursor = *next
		page, err := f.billing.Costs(t.Context(), owner, query)
		if err != nil {
			t.Fatal(err)
		}
		rows, total, next = append(rows, page.Rows...), page.CostNanos, page.NextCursor
	}
	if len(rows) != 3 {
		t.Fatalf("rows %+v, want two runs and the idle remainder", rows)
	}
	third := total / 3
	var sum int64
	runs := map[uuid.UUID]bool{}
	for _, r := range rows {
		sum += r.CostNanos
		if abs(r.CostNanos-third) > 2 || r.WorkloadId == nil || *r.WorkloadId != rel.workload {
			t.Errorf("row %+v, want a third of %d on the workload", r, total)
		}
		if r.TaskId != nil {
			runs[*r.TaskId] = true
		}
	}
	if !runs[first] || !runs[second] {
		t.Fatalf("runs %v, want %s and %s", runs, first, second)
	}
	if abs(sum-total) > 2 {
		t.Fatalf("rows add to %d, the window costs %d", sum, total)
	}
	other := uuid.New()
	none, err := f.billing.Costs(t.Context(), owner, CostQuery{CostScope: CostScope{Start: base, End: base.Add(time.Hour), Workload: &other}, GroupBy: apitypes.UsageCostGroupTask, Limit: 50})
	if err != nil || len(none.Rows) != 0 || none.CostNanos != 0 {
		t.Fatalf("another workload's runs %+v %v, want none", none, err)
	}
}

func TestCostsByTaskAnswerOverThousandsOfEntriesOnAGenericPlan(t *testing.T) {
	t.Parallel()
	const containers = 3000
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	f.account(owner)
	start := time.Now().UTC().Truncate(MeteringPeriod).Add(-4 * MeteringPeriod)
	dbtest.Exec(t, f.pool, `
with run as (
    select uuidv7() as container, uuidv7() as task from generate_series(1, $4::int)
), c as (
    insert into containers (id, workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, stopped_at, stop_reason)
    select container, $1, $2, $3, 'stopped', 1, 250, 1 << 30, now(), 'stopped' from run
), t as (
    insert into tasks (id, workspace_id, workload_id, release_id, status, max_attempts, finished_at)
    select task, $1, $3, $2, 'succeeded', 1, now() from run
), a as (
    insert into attempts (task_id, number, container_id, state, started_at, deadline_at, finished_at)
    select task, 1, container, 'succeeded', $5, now(), now() from run
)
insert into ledger_entries (source_kind, source_id, started_at, ended_at, user_id, workspace_id, app_id, workload_id, billing_owner, rate_class,
                            gpu_count, cpu_millis, memory_bytes, pricing_version, container_nanos, cpu_nanos, memory_nanos, gpu_nanos)
select 'container', container, at, at + make_interval(secs => $6), $7, $1, $8, $3, 'platform_fleet', 'auto', 0, 250, 1 << 30, 'test', 0, 1000, 1000, 0
from run, generate_series($5::timestamptz, $5::timestamptz + 3 * make_interval(secs => $6), make_interval(secs => $6)) as at`,
		ws, rel.id, rel.workload, containers, start, MeteringPeriod.Seconds(), owner, rel.app)
	dbtest.Exec(t, f.pool, "alter database "+dbtest.One[string](t, f.pool, "select quote_ident(current_database())")+" set plan_cache_mode = force_generic_plan")
	f.pool.Reset()

	page, err := f.billing.Costs(t.Context(), owner, CostQuery{CostScope: CostScope{Start: start, End: time.Now()}, GroupBy: apitypes.UsageCostGroupTask, Limit: 10})
	if err != nil || len(page.Rows) != 10 {
		t.Fatalf("a page of %d containers' runs: %d rows, %v", containers, len(page.Rows), err)
	}
}

func TestACostReadStoppedAtItsBoundAsksForAShorterWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	f.account(owner)
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := tx.Exec(t.Context(), "lock table ledger_entries in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() {
		_, err := f.billing.Costs(t.Context(), owner, CostQuery{CostScope: CostScope{Start: time.Now().Add(-time.Hour), End: time.Now()}, GroupBy: apitypes.UsageCostGroupApp, Limit: 50})
		read <- err
	}()
	dbtest.WaitForLockWaits(t, f.pool, 1)
	dbtest.Exec(t, f.pool, "select pg_cancel_backend(pid) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'")
	if err := <-read; apitypes.CodeOf(err) != apitypes.Unavailable {
		t.Fatalf("a cost read stopped at its bound answered %v (%s), want %s", err, apitypes.CodeOf(err), apitypes.Unavailable)
	}
}
