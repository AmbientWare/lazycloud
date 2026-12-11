package billing

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// ran adds a container of owner that ran for d from ready. A pass meters a
// container that stopped long ago only if no earlier pass came first.
func (f *fixture) ran(owner uuid.UUID, ready time.Time, d time.Duration, cpuMillis int64) uuid.UUID {
	f.t.Helper()
	ws := f.workspace(owner)
	rel := f.release(ws)
	stopped := ready.Add(d)
	return f.container(containerSpec{workspace: ws, host: f.host(time.Now()), release: &rel.id, ready: ready, stopped: &stopped, cpuMillis: cpuMillis, memoryBytes: 1 << 30})
}

// cost is what the ledger holds for a metered container.
func (f *fixture) cost(container uuid.UUID) int64 {
	f.t.Helper()
	var cost int64
	for _, e := range f.ledger(container) {
		cost += e.cost
	}
	if cost == 0 {
		f.t.Fatalf("container %s was not metered", container)
	}
	return cost
}

// usage meters one stopped container of owner and returns its cost.
func (f *fixture) usage(owner uuid.UUID, ready time.Time, d time.Duration, cpuMillis int64) int64 {
	f.t.Helper()
	c := f.ran(owner, ready, d, cpuMillis)
	f.meter()
	return f.cost(c)
}

func (f *fixture) account(user uuid.UUID) {
	f.t.Helper()
	if err := ensureAccount(f.t.Context(), f.billing.queries, user); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) now() time.Time {
	f.t.Helper()
	return dbtest.One[time.Time](f.t, f.pool, "select now()")
}

func (f *fixture) grant(g creditGrant) uuid.UUID {
	f.t.Helper()
	id, err := addCredit(f.t.Context(), f.billing.queries, g)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func TestTrialCoversUsageAndNewCreditPaysDebtFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	start := time.Now().UTC().Truncate(time.Hour).Add(-5 * time.Hour)
	// 64 cores for two hours costs more than the $2 trial.
	cost := f.usage(owner, start, 2*time.Hour, 64_000)
	if cost <= TrialNanos {
		t.Fatalf("usage %d does not exceed the trial", cost)
	}
	f.rollup()
	if b := f.balance(owner); b.balance != TrialNanos-cost || b.due {
		t.Fatalf("balance %+v, want %d", b, TrialNanos-cost)
	}

	// Purchased later, it covers the debt before anything else.
	f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:1", amount: 5 * NanosPerUSD, effective: f.now()})
	if !f.balance(owner).due {
		t.Fatal("a grant does not make the balance due")
	}
	f.rollup()
	if b := f.balance(owner); b.balance != 7*NanosPerUSD-cost {
		t.Fatalf("balance after purchase %d, want %d", b.balance, 7*NanosPerUSD-cost)
	}
	var uncovered int64
	if err := f.pool.QueryRow(t.Context(), "select coalesce(sum(cost_nanos - credited_nanos - waived_nanos), 0) from billing_hours where user_id = $1", owner).Scan(&uncovered); err != nil {
		t.Fatal(err)
	}
	if uncovered != 0 {
		t.Fatalf("%d nanodollars of usage left uncovered", uncovered)
	}
	// Granting the same source again changes nothing.
	f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:1", amount: 5 * NanosPerUSD, effective: f.now()})
	f.rollup()
	if b := f.balance(owner); b.balance != 7*NanosPerUSD-cost {
		t.Fatalf("a repeated grant moved the balance to %d", b.balance)
	}
}

// Lots pay in order of expiry and only within their validity: the trial,
// expired between the two usages, pays the earlier one and none of the
// later, which the expiring subscription credit pays before the purchased.
func TestSubscriptionCreditIsSpentBeforePurchasedCredit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	f.account(owner)
	now := time.Now().UTC()
	early := now.Truncate(time.Hour).Add(-6 * time.Hour)
	dbtest.Exec(t, f.pool, "update credit_lots set effective_at = $2, expires_at = $3 where user_id = $1 and kind = 'trial'",
		owner, early.Add(-24*time.Hour), early.Add(2*time.Hour))
	periodEnd := now.Add(20 * 24 * time.Hour)
	f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:1", amount: 10 * NanosPerUSD, effective: now.Add(-48 * time.Hour)})
	f.grant(creditGrant{user: owner, kind: kindSubscription, source: "invoice:1", amount: 25 * NanosPerUSD, effective: now.Add(-48 * time.Hour), expires: &periodEnd})
	first, second := f.ran(owner, early, 10*time.Minute, 1000), f.ran(owner, early.Add(3*time.Hour), time.Hour, 8000)
	f.meter()
	before, cost := f.cost(first), f.cost(second)
	f.rollup()
	var trial, subscription, purchased int64
	if err := f.pool.QueryRow(t.Context(), `
select coalesce(sum(spent_nanos) filter (where kind = 'trial'), 0), coalesce(sum(spent_nanos) filter (where kind = 'subscription'), 0),
       coalesce(sum(spent_nanos) filter (where kind = 'purchased'), 0)
from credit_lots where user_id = $1`, owner).Scan(&trial, &subscription, &purchased); err != nil {
		t.Fatal(err)
	}
	if trial != before || subscription != cost || purchased != 0 {
		t.Fatalf("spent %d trial, %d subscription and %d purchased credit on %d of usage before the trial expired and %d after",
			trial, subscription, purchased, before, cost)
	}
	var covered int64
	if err := f.pool.QueryRow(t.Context(), "select sum(subscription_nanos) from billing_hours where user_id = $1", owner).Scan(&covered); err != nil {
		t.Fatal(err)
	}
	if covered != cost {
		t.Fatalf("subscription coverage %d, want %d", covered, cost)
	}
}

func TestComplimentaryUsageIsPricedAndWaived(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	start := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	dbtest.Exec(t, f.pool, "insert into billing_accounts (user_id, complimentary_since) values ($1, $2)", owner, start.Add(-time.Hour))
	dbtest.Exec(t, f.pool, "insert into billing_balances (user_id, balance_nanos, month_started_at, recheck_at) values ($1, 0, now(), now())", owner)
	cost := f.usage(owner, start, 2*time.Hour, 64_000)
	f.rollup()
	var waived int64
	if err := f.pool.QueryRow(t.Context(), "select sum(waived_nanos) from billing_hours where user_id = $1", owner).Scan(&waived); err != nil {
		t.Fatal(err)
	}
	if b := f.balance(owner); waived != cost || b.balance != 0 || b.monthSpent == 0 && start.Month() == time.Now().UTC().Month() {
		t.Fatalf("waived %d of %d; balance %+v", waived, cost, b)
	}
}

func TestReversalPastSpentCreditIsPaidFromOtherCredit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	f.account(owner)
	dbtest.Exec(t, f.pool, "update credit_lots set effective_at = now() - interval '10 days', expires_at = now() - interval '9 days' where user_id = $1", owner)
	now := time.Now().UTC()
	refunded := f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:1", amount: 5 * NanosPerUSD, effective: now.Add(-48 * time.Hour)})
	cost := f.usage(owner, now.Truncate(time.Hour).Add(-3*time.Hour), time.Hour, 32_000)
	f.rollup()
	if err := f.billing.queries.ReverseCredit(t.Context(), ReverseCreditParams{ID: refunded, ReversedNanos: 5 * NanosPerUSD}); err != nil {
		t.Fatal(err)
	}
	f.rollup()
	if b := f.balance(owner); b.balance != -cost {
		t.Fatalf("balance after refund %d, want %d", b.balance, -cost)
	}
	f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:2", amount: 20 * NanosPerUSD, effective: now})
	f.rollup()
	if b := f.balance(owner); b.balance != 20*NanosPerUSD-cost {
		t.Fatalf("balance after a new purchase %d, want %d", b.balance, 20*NanosPerUSD-cost)
	}
}

func TestSeatsArePaidFromPurchasedCreditOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := time.Now().UTC()
	f.seatRate(now.Add(-24 * time.Hour))
	owner, _, _ := f.seatAccount(1)
	periodEnd := now.Add(20 * 24 * time.Hour)
	f.grant(creditGrant{user: owner, kind: kindSubscription, source: "invoice:1", amount: 25 * NanosPerUSD, effective: now.Add(-48 * time.Hour), expires: &periodEnd})
	other := f.usage(owner, now.Truncate(time.Hour).Add(-time.Hour), 30*time.Minute, 1000)
	f.elapse(kindSeats, owner, 2*time.Hour)
	f.meter()
	seats := dbtest.One[int64](t, f.pool, "select coalesce(sum(cost_nanos), 0)::bigint from ledger_entries where source_kind = 'seats' and user_id = $1", owner)
	if seats == 0 || other == 0 {
		t.Fatalf("seats cost %d and a container %d", seats, other)
	}
	spent := func() (expiring, purchased int64) {
		t.Helper()
		if err := f.pool.QueryRow(t.Context(), `
select coalesce(sum(spent_nanos) filter (where kind <> 'purchased'), 0), coalesce(sum(spent_nanos) filter (where kind = 'purchased'), 0)
from credit_lots where user_id = $1`, owner).Scan(&expiring, &purchased); err != nil {
			t.Fatal(err)
		}
		return expiring, purchased
	}
	f.rollup()
	credit := dbtest.One[int64](t, f.pool, "select sum(amount_nanos)::bigint from credit_lots where user_id = $1", owner)
	if expiring, _ := spent(); expiring != other || f.balance(owner).balance != credit-other-seats {
		t.Fatalf("trial and subscription credit paid %d of %d container and %d seat cost; balance %d of %d credit",
			expiring, other, seats, f.balance(owner).balance, credit)
	}
	f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:1", amount: seats + NanosPerUSD, effective: f.now()})
	f.rollup()
	if expiring, purchased := spent(); expiring != other || purchased != seats {
		t.Fatalf("paid %d from trial and subscription credit and %d from purchased, want %d and %d", expiring, purchased, other, seats)
	}
	// Cost that reaches an hour after its seats were paid is not seat cost.
	closed := f.now().Truncate(MeteringPeriod)
	late := f.usage(owner, closed.Add(-time.Minute), f.now().Sub(closed)+time.Minute, 1000)
	if late == 0 {
		t.Fatal("the late container cost nothing")
	}
	other += late
	f.rollup()
	if expiring, purchased := spent(); expiring != other || purchased != seats {
		t.Fatalf("after later usage in a paid seat hour: %d from trial and subscription credit and %d from purchased, want %d and %d", expiring, purchased, other, seats)
	}
}

// A lot pays for usage up to the instant it expires and none after it,
// whatever else the hour holds, however the usage reaches the ledger and
// however late the rollup runs.
func TestAnExpiredLotPaysNothingForUsageAfterItExpired(t *testing.T) {
	t.Parallel()
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	expired := hour.Add(29*time.Minute + 19*time.Second)
	subscription := func(f *fixture, owner uuid.UUID, invoice string, expires time.Time) uuid.UUID {
		return f.grant(creditGrant{user: owner, kind: kindSubscription, source: "invoice:" + invoice, amount: 25 * NanosPerUSD, effective: hour.Add(-24 * time.Hour), expires: &expires})
	}
	early := func(f *fixture, owner uuid.UUID) uuid.UUID {
		return f.ran(owner, hour.Add(15*time.Minute), 10*time.Minute, 250)
	}
	late := func(f *fixture, owner uuid.UUID) uuid.UUID {
		return f.ran(owner, hour.Add(32*time.Minute+50*time.Second), 55*time.Second, 250)
	}
	// paid is what each expiring lot should have paid, and the trial, which
	// outlives them all.
	type paid struct {
		owner uuid.UUID
		lots  map[uuid.UUID]int64
		trial int64
	}
	for name, usage := range map[string]func(*testing.T, *fixture) paid{
		"usage on both sides of the expiry": func(_ *testing.T, f *fixture) paid {
			owner := f.user()
			f.account(owner)
			lot := subscription(f, owner, "1", expired)
			before, after := early(f, owner), late(f, owner)
			f.meter()
			return paid{owner: owner, lots: map[uuid.UUID]int64{lot: f.cost(before)}, trial: f.cost(after)}
		},
		"a container that ran across the expiry": func(t *testing.T, f *fixture) paid {
			owner := f.user()
			f.account(owner)
			lot := subscription(f, owner, "1", expired)
			across := f.ran(owner, hour.Add(20*time.Minute), 20*time.Minute, 250)
			f.meter()
			var before, after int64
			for _, e := range f.ledger(across) {
				switch {
				case !e.end.After(expired):
					before += e.cost
				case !e.start.Before(expired):
					after += e.cost
				default:
					t.Fatalf("the entry from %s to %s holds usage from both sides of the expiry at %s", e.start, e.end, expired)
				}
			}
			if before == 0 || after == 0 {
				t.Fatalf("the container cost %d before the expiry and %d after it, want some of each", before, after)
			}
			return paid{owner: owner, lots: map[uuid.UUID]int64{lot: before}, trial: after}
		},
		"two lots that expired in the same hour": func(_ *testing.T, f *fixture) paid {
			owner := f.user()
			f.account(owner)
			later := hour.Add(44*time.Minute + 10*time.Second)
			first, second := subscription(f, owner, "1", expired), subscription(f, owner, "2", later)
			before, between, after := early(f, owner), late(f, owner), f.ran(owner, hour.Add(50*time.Minute), 5*time.Minute, 250)
			f.meter()
			return paid{owner: owner, lots: map[uuid.UUID]int64{first: f.cost(before), second: f.cost(between)}, trial: f.cost(after)}
		},
		"seats before the expiry that it may not pay": func(t *testing.T, f *fixture) paid {
			f.seatRate(hour.Add(-48 * time.Hour))
			owner, _, _ := f.seatAccount(2)
			dbtest.Exec(t, f.pool, "insert into usage_cursors (source_kind, source_id, billed_through, held) values ($1, $2, $3, 2)", kindSeats, owner, hour)
			lot := subscription(f, owner, "1", expired)
			after := late(f, owner)
			f.meter()
			seats := dbtest.One[int64](t, f.pool, "select coalesce(sum(seat_nanos), 0)::bigint from ledger_entries where user_id = $1 and started_at < $2", owner, expired)
			if seats == 0 {
				t.Fatal("the seats cost nothing before the expiry")
			}
			return paid{owner: owner, lots: map[uuid.UUID]int64{lot: 0}, trial: f.cost(after)}
		},
		"usage from before the expiry that reaches the ledger after later usage was paid": func(t *testing.T, f *fixture) paid {
			owner := f.user()
			f.account(owner)
			lot := subscription(f, owner, "1", expired)
			after := late(f, owner)
			f.meter()
			f.rollup()
			dbtest.Exec(t, f.pool, "update metering_state set stopped_since = 'epoch'")
			before := early(f, owner)
			f.meter()
			return paid{owner: owner, lots: map[uuid.UUID]int64{lot: f.cost(before)}, trial: f.cost(after)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			want := usage(t, f)
			f.rollup()
			for lot, nanos := range want.lots {
				if spent := dbtest.One[int64](t, f.pool, "select spent_nanos from credit_lots where id = $1", lot); spent != nanos {
					t.Errorf("the lot that expired at %s paid %d, want %d", dbtest.One[time.Time](t, f.pool, "select expires_at from credit_lots where id = $1", lot), spent, nanos)
				}
			}
			if trial := dbtest.One[int64](t, f.pool, "select spent_nanos from credit_lots where user_id = $1 and kind = 'trial'", want.owner); trial != want.trial {
				t.Errorf("the trial paid %d, want %d", trial, want.trial)
			}
		})
	}
}

func TestAnAccountShowsEachCreditWithItsExpiryAndNoDebtForWaivedCost(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	f.account(owner)
	f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:1", amount: 5 * NanosPerUSD, effective: f.now()})
	f.rollup()
	account, err := f.billing.Account(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	trialEnds := dbtest.One[time.Time](t, f.pool, "select expires_at from credit_lots where user_id = $1 and kind = 'trial'", owner)
	if c := account.Credits; len(c) != 2 ||
		c[0].Kind != apitypes.Trial || c[0].RemainingNanos != TrialNanos || c[0].ExpiresAt == nil || !c[0].ExpiresAt.Equal(trialEnds) ||
		c[1].Kind != apitypes.Purchased || c[1].RemainingNanos != 5*NanosPerUSD || c[1].ExpiresAt != nil {
		t.Fatalf("credit shown %+v, want the trial's %d until %s then 5 USD purchased with no expiry", c, TrialNanos, trialEnds)
	}

	// The open cost of a complimentary account's containers is waived when
	// it reaches the ledger.
	const accrued, credit = 90_488_904, TrialNanos + 5*NanosPerUSD
	dbtest.Exec(t, f.pool, "update billing_balances set accrued_nanos = $2 where user_id = $1", owner, accrued)
	if account, err = f.billing.Account(t.Context(), owner); err != nil || account.BalanceNanos != credit-accrued {
		t.Fatalf("balance shown %d (%v), want the credit less %d accrued", account.BalanceNanos, err, accrued)
	}
	f.setAccount(owner, "complimentary_since = now()")
	if account, err = f.billing.Account(t.Context(), owner); err != nil || account.BalanceNanos != credit {
		t.Fatalf("complimentary balance shown %d (%v), want %d", account.BalanceNanos, err, credit)
	}
}
