package billing

import (
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// TestMeteringReadsLiveAndRecentContainersOnly keeps the recurring passes
// proportional to running work: neither metering's reads of containers nor
// the rollup's and enforcement's reads of balances scan their history.
func TestMeteringReadsLiveAndRecentContainersOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	host := f.host(time.Now())
	dbtest.Exec(t, f.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes,
	                                assigned_at, ready_at, stopped_at, stop_reason)
		select $1, $2, (select workload_id from releases where id = $2), 'stopped', $3, 1, 1000, 1 << 30, now() - interval '30 days', now() - interval '30 days',
		       now() - interval '29 days', 'stopped'
		from generate_series(1, 2000)`, ws, rel.id, host)
	dbtest.Exec(t, f.pool, `insert into users (email) select 'bulk' || n || '@example.test' from generate_series(1, 1000) n`)
	dbtest.Exec(t, f.pool, `insert into billing_accounts (user_id) select id from users on conflict do nothing`)
	dbtest.Exec(t, f.pool, `insert into billing_balances (user_id, month_started_at, recheck_at, due)
		select user_id, now(), now() + interval '1 day', false from billing_accounts`)
	dbtest.Exec(t, f.pool, "analyze")
	for _, c := range []struct {
		name, query string
		args        []any
	}{
		{"metered containers", meteredContainers, []any{time.Now().Add(-time.Hour)}},
		{"unfunded accounts", unfundedAccounts, nil},
		{"due balances", claimRollup, nil},
	} {
		plan := dbtest.Explain(t, f.pool, "force_custom_plan", c.query, c.args...)
		if strings.Contains(plan, "Seq Scan on containers") || strings.Contains(plan, "Seq Scan on billing_balances") {
			t.Errorf("%s scans history:\n%s", c.name, plan)
		}
	}
}
