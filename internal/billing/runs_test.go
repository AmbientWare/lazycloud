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
	page, err := f.billing.Costs(t.Context(), owner, CostQuery{
		Start: base, End: base.Add(time.Hour), GroupBy: apitypes.UsageCostGroupTask, App: &rel.app, Workload: &rel.workload, Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 3 {
		t.Fatalf("rows %+v, want two runs and the idle remainder", page.Rows)
	}
	third := page.CostNanos / 3
	var sum int64
	runs := map[uuid.UUID]bool{}
	for _, r := range page.Rows {
		sum += r.CostNanos
		if abs(r.CostNanos-third) > 2 || r.WorkloadId == nil || *r.WorkloadId != rel.workload {
			t.Errorf("row %+v, want a third of %d on the workload", r, page.CostNanos)
		}
		if r.TaskId != nil {
			runs[*r.TaskId] = true
		}
	}
	if !runs[first] || !runs[second] {
		t.Fatalf("runs %v, want %s and %s", runs, first, second)
	}
	if abs(sum-page.CostNanos) > 2 {
		t.Fatalf("rows add to %d, the window costs %d", sum, page.CostNanos)
	}
	other := uuid.New()
	none, err := f.billing.Costs(t.Context(), owner, CostQuery{
		Start: base, End: base.Add(time.Hour), GroupBy: apitypes.UsageCostGroupTask, Workload: &other, Limit: 50,
	})
	if err != nil || len(none.Rows) != 0 || none.CostNanos != 0 {
		t.Fatalf("another workload's runs %+v %v, want none", none, err)
	}
}

// The usage page answers for an account with thousands of containers on the
// plan PostgreSQL keeps when it does not look at the question: every run is
// a row and the rows add up to the window.
func TestCostsByTaskAnswerOverThousandsOfEntriesOnAGenericPlan(t *testing.T) {
	t.Parallel()
	const containers = 3000
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	host := f.host(time.Now())
	stopped := time.Now().UTC().Truncate(time.Microsecond)
	ready := stopped.Truncate(MeteringPeriod).Add(-3*MeteringPeriod - time.Minute)
	dbtest.Exec(t, f.pool, `
with c as (
    insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes,
                            assigned_at, ready_at, stopped_at, stop_reason)
    select $1, $2, (select workload_id from releases where id = $2), 'stopped', $3, 1, 250, 1 << 30, $4, $4, $5, 'stopped'
    from generate_series(1, $6::int) returning id
), t as (
    insert into tasks (workspace_id, workload_id, release_id, status, max_attempts, finished_at)
    select $1, (select workload_id from releases where id = $2), $2, 'succeeded', 1, $5 from c returning id
)
insert into attempts (task_id, number, container_id, state, started_at, deadline_at, finished_at)
select t.id, 1, c.id, 'succeeded', $4, $5, $5
from (select id, row_number() over () as n from t) t join (select id, row_number() over () as n from c) c using (n)`,
		ws, rel.id, host, ready, stopped, containers)
	f.meter()
	dbtest.Exec(t, f.pool, "alter database "+dbtest.One[string](t, f.pool, "select quote_ident(current_database())")+" set plan_cache_mode = force_generic_plan")
	f.pool.Reset()

	var rows int
	var cost int64
	for cursor := ""; ; {
		page, err := f.billing.Costs(t.Context(), owner, CostQuery{
			Start: ready.Add(-time.Hour), End: stopped.Add(time.Hour), GroupBy: apitypes.UsageCostGroupTask, Cursor: cursor, Limit: 200,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Rows {
			cost += r.CostNanos
		}
		if rows += len(page.Rows); page.NextCursor == nil {
			if rows != containers || abs(cost-page.CostNanos) > int64(rows) {
				t.Fatalf("%d rows costing %d, want each of %d containers' runs and the window's %d", rows, cost, containers, page.CostNanos)
			}
			return
		}
		cursor = *page.NextCursor
	}
}

// Splitting a busy account's cost among its runs reads in step with the
// runs and the entries, never with one times the other: a container that
// lives long and serves many short runs has each attempt read a bounded
// number of times, and each attempt reads the entries it ran in, not the
// entries the account's other containers wrote meanwhile.
func TestCostsByTaskReadEachRunAndItsEntriesOnce(t *testing.T) {
	t.Parallel()
	const runs, others = 4000, 20
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	host := f.host(time.Now())
	stopped := time.Now().UTC().Truncate(MeteringPeriod).Add(-time.Hour)
	ready := stopped.Add(-24 * time.Hour)
	busy := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: ready, stopped: &stopped, cpuMillis: 250, memoryBytes: 1 << 30})
	for range others {
		f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: ready, stopped: &stopped, cpuMillis: 250, memoryBytes: 1 << 30})
	}
	dbtest.Exec(t, f.pool, `
with t as (
    insert into tasks (workspace_id, workload_id, release_id, status, max_attempts, finished_at)
    select $1, (select workload_id from releases where id = $2), $2, 'succeeded', 1, $4 from generate_series(1, $5::int) returning id
)
insert into attempts (task_id, number, container_id, state, started_at, deadline_at, finished_at)
select t.id, 1, $3, 'succeeded', $6::timestamptz + (t.n - 1) * $7::interval, $4, $6::timestamptz + t.n * $7::interval
from (select id, row_number() over () as n from t) t`, ws, rel.id, busy, stopped, runs, ready, stopped.Sub(ready)/runs)
	f.meter()
	entries := dbtest.One[int64](t, f.pool, "select count(*) from ledger_entries where user_id = $1", owner)
	dbtest.Exec(t, f.pool, "analyze")

	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	// The plan PostgreSQL keeps without looking at the question, on tables
	// too large to scan whole.
	if _, err := tx.Exec(t.Context(), "set local plan_cache_mode = force_generic_plan; set local enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	rows, err := f.billing.queries.WithTx(tx).CostRows(t.Context(), CostRowsParams{
		ByWorkload: true, ByTask: true, UserID: owner, StartAt: ready.Add(-time.Hour), EndAt: stopped.Add(time.Hour),
		PeriodSeconds: MeteringPeriod.Seconds(), RowLimit: 2 * runs,
	})
	if err != nil {
		t.Fatal(err)
	}
	var tasks int
	for _, r := range rows {
		if r.TaskKey != uuid.Nil {
			tasks++
		}
	}
	read := func(table string) int64 {
		var n int64
		err := tx.QueryRow(t.Context(), "select coalesce(seq_tup_read, 0) + coalesce(idx_tup_fetch, 0) from pg_stat_xact_user_tables where relname = $1", table).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if attempts, ledger := read("attempts"), read("ledger_entries"); tasks != runs || attempts > 2*runs || ledger > entries+2*runs {
		t.Fatalf("%d runs have rows after reading %d attempts and %d entries, want each of %d runs a row, no attempt read more than twice and the %d entries read once and again by at most two for each run",
			tasks, attempts, ledger, runs, entries)
	}
}

// A cost read the server stops at its bound answers that the window holds
// too much, which a caller can act on, and not as a failure of the server.
func TestACostReadStoppedAtItsBoundAsksForAShorterWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	f.account(owner)
	f.billing.costReadTimeout = 100 * time.Millisecond
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := tx.Exec(t.Context(), "lock table ledger_entries in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	_, err = f.billing.Costs(t.Context(), owner, CostQuery{Start: time.Now().Add(-time.Hour), End: time.Now(), GroupBy: apitypes.UsageCostGroupApp, Limit: 50})
	if apitypes.CodeOf(err) != apitypes.Unavailable {
		t.Fatalf("a cost read stopped at its bound answered %v (%s), want %s", err, apitypes.CodeOf(err), apitypes.Unavailable)
	}
}
