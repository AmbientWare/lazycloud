// Package web serves the dashboard page and the JSON behind it.
package web

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json/v2"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"revenue-dashboard/assets"
	"revenue-dashboard/internal/revenue"
)

//go:embed page.html
var pageHTML string

var page = template.Must(template.Must(template.New("page").Funcs(template.FuncMap{
	"syncEvery": func() int { return revenue.SyncMinutes },
	"time":      func(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04 UTC") },
	"clock":     func(t time.Time) string { return t.UTC().Format("15:04 UTC") },
	"weekday":   func(d revenue.Day) string { return d.Start().Format("Mon") },
	"day":       func(d revenue.Day) string { return d.Start().Format("2 Jan") },
	"upper":     strings.ToUpper,
	"money":     money,
	"amounts":   func(t revenue.Totals) []int64 { return []int64{t.SalesCents, t.RefundsCents, t.NetCents} },
	"change":    newChange,
	"chart":     newChart,
	"weeks":     newWeeks,
}).Parse(pageHTML)).ParseFS(assets.Files, "*"))

type change struct{ Class, Text, Note string }

func newChange(percent *float64) change {
	switch {
	case percent == nil:
		return change{Text: "No comparison", Note: "No sales in the 7 days before"}
	case *percent > 0:
		return change{Class: "up", Text: fmt.Sprintf("Up %g%%", *percent), Note: "on the 7 days before"}
	case *percent < 0:
		return change{Class: "down", Text: fmt.Sprintf("Down %g%%", -*percent), Note: "on the 7 days before"}
	}
	return change{Text: "No change", Note: "on the 7 days before"}
}

type week struct {
	Title    string
	Currency string
	Days     []revenue.DayPoint
}

func newWeeks(summary revenue.CurrencySummary) []week {
	before, after := summary.Weeks()
	latestFirst := func(days []revenue.DayPoint) []revenue.DayPoint {
		days = slices.Clone(days)
		slices.Reverse(days)
		return days
	}
	return []week{
		{Title: "Last 7 days", Currency: summary.Currency, Days: latestFirst(after)},
		{Title: "The 7 days before", Currency: summary.Currency, Days: latestFirst(before)},
	}
}

// New builds the app over whatever loads the ledger.
func New(load func(context.Context) (revenue.Ledger, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", answer(load, "text/html; charset=utf-8", func(body *bytes.Buffer, dashboard revenue.Dashboard) error {
		return page.Execute(body, dashboard)
	}))
	mux.HandleFunc("GET /api/revenue", answer(load, "application/json", func(body *bytes.Buffer, dashboard revenue.Dashboard) error {
		return json.MarshalWrite(body, dashboard)
	}))
	return mux
}

func answer(load func(context.Context) (revenue.Ledger, error), contentType string, write func(*bytes.Buffer, revenue.Dashboard) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ledger, err := load(r.Context())
		var body bytes.Buffer
		if err == nil {
			err = write(&body, revenue.Summarize(ledger, time.Now()))
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "error", err)
			http.Error(w, "the revenue could not be read; try again", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = body.WriteTo(w)
	}
}
