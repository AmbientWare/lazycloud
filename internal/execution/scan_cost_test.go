package execution

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

const (
	tasksPerStoppedContainer = 10
	seededHistory            = 1_000
	grownHistory             = 20_000
	liveScanRowLimit         = 500
)

func addHistory(t *testing.T, pool *pgxpool.Pool, f releaseFixture, host uuid.UUID, tasks int) {
	t.Helper()
	dbtest.Exec(t, pool, `
with ctr as (
    insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes,
                            stop_reason, assigned_at, ready_at, stopped_at)
    select $1, $2, $4, 'stopped', $3, 1, 1000, 1 << 29, 'stopped', now() - interval '2 days', now() - interval '2 days', now() - interval '1 day'
    from generate_series(1, $5::int / $6::int)
    returning id
), numbered as (
    select id, row_number() over () as n from ctr
), task as (
    insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, started_at, finished_at)
    select $1, $4, $2, 'succeeded', 1, 1, now() - interval '2 days', now() - interval '1 day'
    from generate_series(1, $5)
    returning id
), task_numbered as (
    select id, row_number() over () as n from task
)
insert into attempts (task_id, number, container_id, state, started_at, deadline_at, finished_at)
select tn.id, 1, c.id, 'succeeded', now() - interval '2 days', now() - interval '1 day', now() - interval '1 day'
from task_numbered tn join numbered c on c.n = (tn.n - 1) / $6::int + 1`,
		f.workspace, f.release, host, f.workload, tasks, tasksPerStoppedContainer)
}

func summary(plan string) string {
	var buffers, timing string
	planning := false
	for _, line := range strings.Split(plan, "\n") {
		line = strings.TrimSpace(line)
		planning = planning || line == "Planning:"
		if buffers == "" && !planning && strings.HasPrefix(line, "Buffers:") {
			buffers = line
		}
		if strings.HasPrefix(line, "Execution Time:") {
			timing = line
		}
	}
	return timing + ", " + buffers
}

// explainAs explains query as a prepared statement under plan_cache_mode
// mode, in a transaction it rolls back: force_custom_plan plans it with the
// arguments, force_generic_plan as a statement reused across arguments may.
// The arguments go into the EXECUTE as literals of the statement's parameter
// types, since an EXPLAIN given parameters plans with their values in either
// mode.
func explainAs(t *testing.T, pool *pgxpool.Pool, mode, query string, args ...any) string {
	t.Helper()
	errRollback := errors.New("rollback")
	var plan string
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "select set_config('plan_cache_mode', $1, true)", mode); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), "prepare explained as "+query); err != nil {
			return err
		}
		var types []string
		if err := tx.QueryRow(t.Context(), "select parameter_types::text[] from pg_prepared_statements where name = 'explained'").Scan(&types); err != nil {
			return err
		}
		literals := make([]string, len(args))
		for n, arg := range args {
			if err := tx.QueryRow(t.Context(), "select quote_nullable($1::"+types[n]+")", arg).Scan(&literals[n]); err != nil {
				return err
			}
			literals[n] += "::" + types[n]
		}
		execute := "execute explained"
		if len(literals) > 0 {
			execute += "(" + strings.Join(literals, ", ") + ")"
		}
		rows, err := tx.Query(t.Context(), "explain (analyze, buffers, costs off) "+execute)
		if err != nil {
			return err
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		plan = strings.Join(lines, "\n")
		if _, err := tx.Exec(t.Context(), "deallocate explained"); err != nil {
			return err
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatalf("explain: %v", err)
	}
	return plan
}

// buffers is the most shared buffers one relation scan of a plan touched
// while executing, over all its loops, which a walk over many rows
// dominates. Planning is left out, and so are the writes and locks of the
// nodes above the scans: their heap, visibility map and index upkeep per row
// varies by dozens of pages with what vacuum and B-tree splits left behind.
func buffers(plan string) int {
	relationScans := []string{
		"Seq Scan", "Index Scan", "Index Only Scan", "Bitmap Heap Scan", "Bitmap Index Scan", "Tid Scan", "Tid Range Scan",
	}
	most, scanning := 0, false
	for _, line := range strings.Split(plan, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "->"))
		if line == "Planning:" || strings.HasPrefix(line, "Planning Time:") {
			break
		}
		if strings.Contains(line, "(actual") || strings.Contains(line, "(never executed)") {
			scanning = false
			for _, node := range relationScans {
				scanning = scanning || strings.HasPrefix(line, node+" ")
			}
			continue
		}
		if !scanning || !strings.HasPrefix(line, "Buffers:") {
			continue
		}
		total := 0
		for _, field := range strings.Fields(line) {
			for _, kind := range []string{"hit=", "read="} {
				if n, ok := strings.CutPrefix(field, kind); ok {
					if v, err := strconv.Atoi(n); err == nil {
						total += v
					}
				}
			}
		}
		most = max(most, total)
	}
	return most
}

type scan struct {
	name  string
	query string
	args  []any
}

func costAt(t *testing.T, pool *pgxpool.Pool, scans []scan, label string, limit int) map[string]int {
	t.Helper()
	cost := map[string]int{}
	for _, s := range scans {
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			plan := explainAs(t, pool, mode, s.query, s.args...)
			cost[s.name] = max(cost[s.name], buffers(plan))
			node, rows := widestRead(plan)
			t.Logf("%s, %s, %s: %s, scans read %d, widest read %d rows", label, s.name, mode, summary(plan), buffers(plan), rows)
			if limit > 0 && rows > limit {
				t.Errorf("%s: %s (%s) reads %d rows in %q:\n%s", label, s.name, mode, rows, node, plan)
			}
		}
	}
	return cost
}

func widestRead(plan string) (string, int) {
	var node, widest string
	most := 0
	for _, line := range strings.Split(plan, "\n") {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "->"))
		if strings.Contains(trimmed, "(actual") {
			node = ""
			for _, table := range []string{" on tasks", " on attempts", " on containers"} {
				if strings.Contains(trimmed, table) {
					node = trimmed
				}
			}
			if node != "" {
				rows := planNumber(trimmed, "rows=") * max(planNumber(trimmed, "loops="), 1)
				if rows > most {
					most, widest = rows, node
				}
			}
			continue
		}
		if node != "" && strings.HasPrefix(trimmed, "Rows Removed by") {
			_, n, _ := strings.Cut(trimmed, ": ")
			if v, err := strconv.Atoi(n); err == nil && v > most {
				most, widest = v, node
			}
		}
	}
	return widest, most
}

func planNumber(line, key string) int {
	_, rest, ok := strings.Cut(line, key)
	if !ok {
		return 0
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		end = len(rest)
	}
	v, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0
	}
	return v
}

const costSlack = 20

func constantCost(t *testing.T, small, large map[string]int, grown string) {
	t.Helper()
	for name, before := range small {
		if after := large[name]; after > before+costSlack && after > 2*before {
			t.Errorf("%s reads %d buffers after %s, %d before: its cost follows the grown rows", name, after, grown, before)
		}
	}
}

// Recurring planner, recovery and idle passes, and each host report, read
// partial indexes of live rows, so their cost does not grow with retained
// history.
func TestRecurringScansReadOnlyLiveRows(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	f := deployedFunction(t, pool, `{"autoscaler": {"max_containers": 5}}`)
	host := newHost(t, pool)
	queueTasks(t, pool, f, 20, 0)
	busy := readyContainer(t, pool, f, host, time.Minute)
	attemptOn(t, pool, f, busy, 0)
	readyContainer(t, pool, f, host, time.Minute)

	scans := []scan{
		{"planning releases", planningReleases, []any{uuid.Nil, planningBatch}},
		{"serving releases", servingReleases, []any{int32(startFailureLimit), uuid.Nil, int32(planningBatch)}},
		{"pod releases", podReleases, []any{int32(startFailureLimit), uuid.Nil, int32(planningBatch)}},
		{"live work", hasLiveWork, nil},
		{"idle containers", lockIdleContainers, []any{f.release, 0.0, 5}},
		{"idle instances", drainIdleInstances, []any{int32(100)}},
		{"unserved instances", drainUnservedInstances, nil},
		{"unserved pending instances", stopUnservedPendingInstances, nil},
		{"automatic snapshots", takeAutomaticSnapshots, []any{nil}},
		{"stale snapshots", failStaleSnapshots, []any{SnapshotDeadline.Seconds()}},
		{"stale filesystem images", failStaleFilesystemImages, []any{PublishDeadline.Seconds()}},
		{"overdue attempts", overdueAttempts, []any{time.Time{}, uuid.Nil, recoveryBatch}},
		{"stuck starts", stuckStartingContainers, []any{StartTimeout.Seconds(), time.Time{}, uuid.Nil, recoveryBatch}},
		{"host containers", liveContainersOnHost, []any{host}},
		{"ended attempts on host", endedAttemptsOnHost, []any{&host, cancelDerivedAfterEnd.Seconds()}},
	}
	addHistory(t, pool, f, host, seededHistory)
	dbtest.Exec(t, pool, "analyze")
	small := costAt(t, pool, scans, fmt.Sprintf("%d finished tasks", seededHistory), 0)
	addHistory(t, pool, f, host, grownHistory)
	dbtest.Exec(t, pool, "analyze")
	large := costAt(t, pool, scans, fmt.Sprintf("%d finished tasks", seededHistory+grownHistory), liveScanRowLimit)
	constantCost(t, small, large, fmt.Sprintf("%d more finished tasks and %d more stopped containers", grownHistory, grownHistory/tasksPerStoppedContainer))
}
