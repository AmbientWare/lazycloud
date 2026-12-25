package revenue

import (
	"maps"
	"math"
	"slices"
	"time"
)

const staleAfter = 3 * SyncMinutes * time.Minute

// DayPoint is one day of one currency.
type DayPoint struct {
	Day    Day    `json:"day"`
	Totals Totals `json:"totals"`
}

// CurrencySummary is the last seven days of one currency against the seven
// before.
type CurrencySummary struct {
	Currency string `json:"currency"`
	ThisWeek Totals `json:"this_week"`
	LastWeek Totals `json:"last_week"`
	// ChangePercent is nil when the week before had no net revenue.
	ChangePercent *float64   `json:"change_percent"`
	Days          []DayPoint `json:"days"`
}

// Weeks splits the days into the seven before and the last seven.
func (c CurrencySummary) Weeks() (before, after []DayPoint) {
	split := len(c.Days) - weekDays
	return c.Days[:split], c.Days[split:]
}

// Dashboard is what the page and the JSON route show.
type Dashboard struct {
	RefreshedAt *time.Time        `json:"refreshed_at"`
	Stale       bool              `json:"stale"`
	Failure     *SyncFailure      `json:"failure"`
	Currencies  []CurrencySummary `json:"currencies"`
}

// Summarize compares the last seven days with the seven before, per currency.
//
// The weeks end on the day of the last refresh, not today, so days nobody
// synced never show up as days without sales.
func Summarize(ledger Ledger, now time.Time) Dashboard {
	if ledger.RefreshedAt == nil {
		return Dashboard{Stale: true, Failure: ledger.Failure}
	}
	first := dayOf(*ledger.RefreshedAt).plus(1 - historyDays)
	stored := map[Day]map[string]Totals{}
	currencies := map[string]bool{}
	for _, day := range ledger.Days {
		if day.Day < first {
			continue
		}
		stored[day.Day] = day.ByCurrency
		for currency := range day.ByCurrency {
			currencies[currency] = true
		}
	}
	dashboard := Dashboard{
		RefreshedAt: ledger.RefreshedAt,
		Stale:       now.Sub(*ledger.RefreshedAt) > staleAfter,
		Failure:     ledger.Failure,
	}
	for _, currency := range slices.Sorted(maps.Keys(currencies)) {
		summary := CurrencySummary{Currency: currency}
		for offset := range historyDays {
			day := first.plus(offset)
			summary.Days = append(summary.Days, DayPoint{Day: day, Totals: stored[day][currency]})
		}
		before, after := summary.Weeks()
		summary.LastWeek, summary.ThisWeek = sum(before), sum(after)
		if last := summary.LastWeek.NetCents; last > 0 {
			change := float64(summary.ThisWeek.NetCents-last) * 100 / float64(last)
			summary.ChangePercent = new(math.Round(change*10) / 10)
		}
		dashboard.Currencies = append(dashboard.Currencies, summary)
	}
	return dashboard
}

func sum(points []DayPoint) Totals {
	var total Totals
	for _, point := range points {
		total = total.plus(point.Totals.SalesCents, point.Totals.RefundsCents)
	}
	return total
}
