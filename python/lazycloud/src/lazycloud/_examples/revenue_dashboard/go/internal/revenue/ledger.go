// Package revenue turns Stripe transactions into the daily totals the page
// shows.
package revenue

import (
	"cmp"
	"context"
	"slices"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

// SyncMinutes is how often the schedule reads Stripe.
const SyncMinutes = 15

const (
	historyDays = 14
	weekDays    = 7
	ledgerKey   = "ledger"
)

// Day is a UTC day, such as 2026-11-23. Days compare in date order.
type Day string

func dayOf(moment time.Time) Day { return Day(moment.UTC().Format(time.DateOnly)) }

// Start is the day's first moment.
func (d Day) Start() time.Time {
	start, _ := time.Parse(time.DateOnly, string(d))
	return start
}

func (d Day) plus(days int) Day { return dayOf(d.Start().AddDate(0, 0, days)) }

// Totals are sales and refunds in one currency, in its smallest unit: cents for
// USD, yen for JPY.
type Totals struct {
	SalesCents   int64 `json:"sales_cents"`
	RefundsCents int64 `json:"refunds_cents"`
	NetCents     int64 `json:"net_cents"`
}

func (t Totals) plus(sales, refunds int64) Totals {
	return Totals{
		SalesCents:   t.SalesCents + sales,
		RefundsCents: t.RefundsCents + refunds,
		NetCents:     t.NetCents + sales - refunds,
	}
}

// DayTotals is one day. Currencies are never added together.
type DayTotals struct {
	Day        Day               `json:"day" schema:"format=date"`
	ByCurrency map[string]Totals `json:"by_currency"`
}

// SyncFailure is why the latest sync failed.
type SyncFailure struct {
	FailedAt time.Time `json:"failed_at"`
	Reason   string    `json:"reason"`
}

// Ledger is everything the page shows, stored as one map value so a reader
// never sees half a sync.
type Ledger struct {
	RefreshedAt *time.Time   `json:"refreshed_at"`
	Days        []DayTotals  `json:"days"`
	Failure     *SyncFailure `json:"failure"`
}

// Store is the map that holds the ledger.
type Store = lazycloud.Map[Ledger]

// Load reads the ledger, which is empty before the first sync.
func Load(ctx context.Context, store Store) (Ledger, error) {
	ledger, _, err := store.Get(ctx, ledgerKey)
	return ledger, err
}

// Transaction is one Stripe balance transaction: money that moved in or out of
// the account.
type Transaction struct {
	ID       string
	Type     string
	Amount   int64
	Currency string
	Created  time.Time
}

// Refresh replaces the days since the last sync with what Stripe says now.
//
// Each day read is rebuilt whole, so running a sync twice never counts a
// payment twice. A failed read keeps the old totals and their old refresh time,
// and records why, so the page can say the numbers are old.
func Refresh(ctx context.Context, store Store, now time.Time, fetch func(ctx context.Context, since time.Time) ([]Transaction, error)) (Ledger, error) {
	ledger, err := Load(ctx, store)
	if err != nil {
		return ledger, err
	}
	today := dayOf(now)
	first := refetchFrom(ledger.RefreshedAt, today)
	transactions, failure := fetch(ctx, first.Start())
	if failure != nil {
		ledger.Failure = &SyncFailure{FailedAt: now, Reason: failure.Error()}
		return ledger, cmp.Or(store.Set(ctx, ledgerKey, ledger), failure)
	}
	ledger = Ledger{
		RefreshedAt: &now,
		Days:        mergeDays(ledger.Days, dailyTotals(transactions, first, today)),
	}
	return ledger, store.Set(ctx, ledgerKey, ledger)
}

// refetchFrom is the first day to read again from Stripe. A day that ended
// before the last sync cannot gain transactions, so only the days since then
// are read, and never more than the page shows.
func refetchFrom(refreshedAt *time.Time, today Day) Day {
	oldest := today.plus(1 - historyDays)
	if refreshedAt == nil {
		return oldest
	}
	return max(oldest, dayOf(*refreshedAt))
}

// dailyTotals are the totals for every day from first to last, days without
// sales included. A refund counts on the day Stripe booked it, not on the day of
// the sale. Fees, payouts and disputes are not revenue and are skipped.
func dailyTotals(transactions []Transaction, first, last Day) []DayTotals {
	var days []DayTotals
	for day := first; day <= last; day = day.plus(1) {
		days = append(days, DayTotals{Day: day, ByCurrency: map[string]Totals{}})
	}
	for _, t := range transactions {
		i := slices.IndexFunc(days, func(d DayTotals) bool { return d.Day == dayOf(t.Created) })
		if i < 0 {
			continue
		}
		totals := days[i].ByCurrency
		switch t.Type {
		case "charge", "payment":
			totals[t.Currency] = totals[t.Currency].plus(t.Amount, 0)
		// Stripe books these as negative amounts, except a refund that failed
		// and came back.
		case "refund", "payment_refund", "payment_reversal", "payment_failure_refund", "refund_failure":
			totals[t.Currency] = totals[t.Currency].plus(0, -t.Amount)
		}
	}
	return days
}

// mergeDays keeps the stored days before the first fresh one, adds the fresh
// ones and trims them to the history.
func mergeDays(stored, fresh []DayTotals) []DayTotals {
	merged := slices.DeleteFunc(slices.Clone(stored), func(d DayTotals) bool { return d.Day >= fresh[0].Day })
	merged = append(merged, fresh...)
	return merged[max(0, len(merged)-historyDays):]
}
