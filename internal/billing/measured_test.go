package billing

import (
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// CPU and memory bill at the greater of the reservation and measured use:
// a period that used more than it held bills what it used, one that used
// less, or reported nothing, bills the reservation. Recent periods read the
// samples and older ones the minutes, so nothing counts twice.
func TestMeteringBillsTheGreaterOfReservationAndMeasuredUse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	stopped := base.Add(45 * time.Minute)
	host := f.host(time.Now())
	reserved := Shape{Owner: OwnerPlatformFleet, Class: ClassAuto, CPUMillis: 500, MemoryBytes: 1 << 30}
	c := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: base, stopped: &stopped, cpuMillis: 500, memoryBytes: 1 << 30})

	// First period: two cores and 2 GiB, from the folded minutes.
	dbtest.Exec(t, f.pool, `insert into container_metric_minutes (container_id, minute, samples, interval_ms, cpu_usage_usec, memory_rss_bytes,
            memory_swap_bytes, network_rx_bytes, network_tx_bytes, disk_read_bytes, disk_write_bytes)
select $1, $2::timestamptz + interval '1 minute' * g, 12, 60000, 120000000, 2147483648, 0, 0, 0, 0, 0
from generate_series(0, 14) g`, c, base)
	// Second period: a tenth of a core, under the reservation.
	dbtest.Exec(t, f.pool, `insert into container_metric_minutes (container_id, minute, samples, interval_ms, cpu_usage_usec, memory_rss_bytes,
            memory_swap_bytes, network_rx_bytes, network_tx_bytes, disk_read_bytes, disk_write_bytes)
select $1, $2::timestamptz + interval '15 minutes' + interval '1 minute' * g, 12, 60000, 6000000, 104857600, 0, 0, 0, 0, 0
from generate_series(0, 14) g`, c, base)
	// The third reported nothing. A minute whose samples are still kept is
	// read from the samples, so it does not count twice.
	dbtest.Exec(t, f.pool, `insert into container_metric_samples (container_id, sampled_at, interval_ms, cpu_usage_usec, memory_rss_bytes,
            memory_swap_bytes, network_rx_bytes, network_tx_bytes, disk_read_bytes, disk_write_bytes)
values ($1, $2::timestamptz + interval '20 minutes 5 seconds', 5000, 50000, 104857600, 0, 0, 0, 0, 0)`, c, base)

	f.meter()
	got := f.ledger(c)
	if len(got) != 3 {
		t.Fatalf("entries %+v, want three periods", got)
	}
	used := reserved
	used.CPUMillis, used.MemoryBytes = 2000, 2<<30
	for n, want := range []Shape{used, reserved, reserved} {
		if cost := f.expected(got[n].start, want, MeteringPeriod); got[n].cost != cost {
			t.Errorf("period %d costs %d, want %d for %+v", n, got[n].cost, cost, want)
		}
	}
	var millis, bytes int64
	if err := f.pool.QueryRow(t.Context(), "select cpu_millis, memory_bytes from ledger_entries where source_id = $1 order by started_at limit 1", c).Scan(&millis, &bytes); err != nil {
		t.Fatal(err)
	}
	if millis != 2000 || bytes != 2<<30 {
		t.Fatalf("the ledger records %d millicores and %d bytes, want what it billed", millis, bytes)
	}
}

// A period is written only once observability's watermark passes its end:
// ingest refuses samples older than the watermark, so use before it is
// complete. Until then the period accrues at the reservation, and a sample
// that lands late is billed once the period closes.
func TestMeteringWaitsForMeasuredUseBeforeClosingAPeriod(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	stopped := base.Add(15 * time.Minute)
	host := f.host(time.Now())
	reserved := Shape{Owner: OwnerPlatformFleet, Class: ClassAuto, CPUMillis: 500, MemoryBytes: 1 << 30}
	c := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: base, stopped: &stopped, cpuMillis: 500, memoryBytes: 1 << 30})
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", base.Add(10*time.Minute))

	f.meter()
	if got := f.ledger(c); len(got) != 0 {
		t.Fatalf("entries %+v before the period's use is complete", got)
	}
	if b := f.balance(owner); b.accrued != f.expected(base, reserved, 15*time.Minute) {
		t.Fatalf("accrued %d, want the open period at its reservation", b.accrued)
	}

	// Two cores' worth of samples for the whole period land before the
	// watermark passes it.
	dbtest.Exec(t, f.pool, `insert into container_metric_samples (container_id, sampled_at, interval_ms, cpu_usage_usec, memory_rss_bytes,
            memory_swap_bytes, network_rx_bytes, network_tx_bytes, disk_read_bytes, disk_write_bytes)
select $1, $2::timestamptz + interval '5 seconds' * g, 5000, 10000000, 1073741824, 0, 0, 0, 0, 0
from generate_series(0, 179) g`, c, base)
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", base.Add(16*time.Minute))
	f.meter()
	used := reserved
	used.CPUMillis = 2000
	got := f.ledger(c)
	if len(got) != 1 || got[0].cost != f.expected(base, used, 15*time.Minute) {
		t.Fatalf("entries %+v, want one period billed at two cores (%d)", got, f.expected(base, used, 15*time.Minute))
	}
}

// A stopped container's cost is accrued while its entries wait for the
// watermark and no longer once they are written, so the balance counts it
// once.
func TestAccruedCostEndsWhenItsEntriesAreWritten(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	base := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	stopped := base.Add(15 * time.Minute)
	c := f.container(containerSpec{workspace: ws, host: f.host(time.Now()), release: &rel.id, ready: base, stopped: &stopped, cpuMillis: 500, memoryBytes: 1 << 30})
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", base.Add(10*time.Minute))
	f.meter()
	if b := f.balance(owner); b.accrued == 0 || b.live != 0 {
		t.Fatalf("a stopped container that waits for the watermark: accrued %d over %d live", b.accrued, b.live)
	}

	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = $1", base.Add(16*time.Minute))
	f.meter()
	f.rollup()
	var cost int64
	for _, e := range f.ledger(c) {
		cost += e.cost
	}
	account, err := f.billing.Account(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	if b := f.balance(owner); cost == 0 || b.accrued != 0 || account.BalanceNanos != TrialNanos-cost {
		t.Fatalf("once the ledger holds its %d: accrued %d, balance shown %d, want %d", cost, b.accrued, account.BalanceNanos, TrialNanos-cost)
	}
}

// A pass clears accrued cost that no container explains, so an account
// with credit left leaves its retention period and its work is admitted.
func TestAPassClearsAccruedCostNoContainerExplains(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	f.account(owner)
	dbtest.Exec(t, f.pool, "update billing_balances set accrued_nanos = balance_nanos + 1 where user_id = $1", owner)
	dbtest.Exec(t, f.pool, "insert into unfunded_periods (user_id) values ($1)", owner)

	f.meter()
	if b := f.balance(owner); b.accrued != 0 {
		t.Fatalf("an account no container was metered for keeps %d accrued", b.accrued)
	}
	if _, err := f.billing.SweepRetention(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*)::int from unfunded_periods where user_id = $1", owner); n != 0 {
		t.Fatal("a positive balance did not end the retention period")
	}
	if _, err := f.admit(Request{Workspace: ws, Cold: true}); err != nil {
		t.Fatalf("work for an account with credit: %v", err)
	}
}
