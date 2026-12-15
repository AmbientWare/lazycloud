package notifications

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

// AdminAlerts returns the alert settings, empty before an administrator
// sets them.
func (n *Notifications) AdminAlerts(ctx context.Context) (apitypes.AdminAlerts, error) {
	return readAdminAlerts(ctx, n.queries)
}

func readAdminAlerts(ctx context.Context, q *Queries) (apitypes.AdminAlerts, error) {
	row, err := q.AdminAlerts(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return apitypes.AdminAlerts{}, nil
	}
	if err != nil {
		return apitypes.AdminAlerts{}, fmt.Errorf("read admin alerts: %w", err)
	}
	return apitypes.AdminAlerts{Email: row.Email, HourlyLimitMicros: row.HourlyLimitMicros, DailyLimitMicros: row.DailyLimitMicros}, nil
}

// SetAdminAlerts replaces the alert settings. Spend already over a changed
// limit alerts on the next check.
func (n *Notifications) SetAdminAlerts(ctx context.Context, a apitypes.AdminAlerts) error {
	if err := n.queries.SetAdminAlerts(ctx, SetAdminAlertsParams{
		Email: a.Email, HourlyLimitMicros: a.HourlyLimitMicros, DailyLimitMicros: a.DailyLimitMicros,
	}); err != nil {
		return fmt.Errorf("set admin alerts: %w", err)
	}
	return nil
}

// Alert is an administrator alert: its subject, which also heads the body,
// a few labelled facts, what a person wrote and a closing note. ReplyTo is
// that person's address.
type Alert struct {
	Subject string
	Facts   []Fact
	Message string
	Note    string
	ReplyTo string
}

// Fact is one labelled value; Link, when set, is where the value points.
type Fact struct{ Label, Value, Link string }

// EnqueueAdminAlert queues an alert to the administrators' address in tx;
// nothing when no address is set.
func EnqueueAdminAlert(ctx context.Context, tx pgx.Tx, alert Alert) error {
	settings, err := readAdminAlerts(ctx, New(tx))
	if err != nil || settings.Email == "" {
		return err
	}
	return enqueueAlert(ctx, tx, settings.Email, alert)
}

func enqueueAlert(ctx context.Context, tx pgx.Tx, to string, a Alert) error {
	h := html.EscapeString
	var text, body strings.Builder
	text.WriteString(a.Subject + "\n\n")
	body.WriteString(`<table style="border-collapse:collapse;width:100%;font-size:14px">`)
	for _, f := range a.Facts {
		text.WriteString(f.Label + ": " + f.Value + "\n")
		value := h(f.Value)
		if f.Link != "" {
			value = `<a href="` + h(f.Link) + `" style="color:#1a1a1a">` + value + `</a>`
		}
		body.WriteString(`<tr style="border-top:1px solid #eee"><td style="padding:8px 0;color:#777">` + h(f.Label) +
			`</td><td style="padding:8px 0;text-align:right;font-weight:500">` + value + `</td></tr>`)
	}
	body.WriteString(`</table>`)
	if a.Message != "" {
		text.WriteString("\n" + a.Message + "\n")
		body.WriteString(`<p style="margin:20px 0 0;font-size:14px;white-space:pre-wrap">` + h(a.Message) + `</p>`)
	}
	if a.Note != "" {
		text.WriteString("\n" + a.Note + "\n")
		body.WriteString(`<p style="margin:20px 0 0;font-size:13px;color:#888">` + h(a.Note) + `</p>`)
	}
	_, err := Enqueue(ctx, tx, Email{To: to, ReplyTo: a.ReplyTo, Subject: a.Subject, HTML: Page(a.Subject, body.String()), Text: text.String()})
	return err
}

// AlertSpend emails the administrators when the platform fleet's spend, per
// hour now and over the last 24 hours, crosses a limit: once per crossing,
// again only after spend falls back under it. Concurrent checks serialize on
// the settings row.
func (n *Notifications) AlertSpend(ctx context.Context, hourlyMicros, dailyMicros int64) error {
	err := pgx.BeginFunc(ctx, n.pool, func(tx pgx.Tx) error {
		q := n.queries.WithTx(tx)
		row, err := q.LockAdminAlerts(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		over := func(limit *int64, spent int64) bool { return row.Email != "" && limit != nil && spent > *limit }
		hourly, daily := over(row.HourlyLimitMicros, hourlyMicros), over(row.DailyLimitMicros, dailyMicros)
		for _, c := range []struct {
			crossed bool
			alert   string
			limit   *int64
		}{
			{hourly && !row.HourlyOver, "hourly", row.HourlyLimitMicros},
			{daily && !row.DailyOver, "daily", row.DailyLimitMicros},
		} {
			if !c.crossed {
				continue
			}
			if err := enqueueAlert(ctx, tx, row.Email, Alert{
				Subject: "Fleet spend is over your " + c.alert + " limit",
				Facts: []Fact{
					{Label: "Now", Value: dollars(hourlyMicros) + " an hour"},
					{Label: "Last 24 hours", Value: dollars(dailyMicros)},
					{Label: "Limit", Value: dollars(*c.limit)},
				},
				Note: "Change limits under Settings, Admin, Spend.",
			}); err != nil {
				return err
			}
		}
		if hourly == row.HourlyOver && daily == row.DailyOver {
			return nil
		}
		return q.SetSpendOver(ctx, SetSpendOverParams{HourlyOver: hourly, DailyOver: daily})
	})
	if err != nil {
		return fmt.Errorf("alert fleet spend: %w", err)
	}
	return nil
}

func dollars(micros int64) string {
	cents := (micros + 5_000) / 10_000
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}
