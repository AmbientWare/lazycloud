// Revenue-dashboard shows the last two weeks of sales, read from Stripe.
//
// Store the Stripe key with `go run . configure`, then deploy with
// `lazycloud deploy`.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"revenue-dashboard/internal/revenue"
	"revenue-dashboard/internal/stripe"
	"revenue-dashboard/internal/web"
)

var app = lazycloud.NewApp("revenue_dashboard")

var stripeAPIKey = lazycloud.Secret{Name: "STRIPE_API_KEY"}

// A value stored with Set expires after seven days, so a ledger no sync has
// refreshed for a week disappears and the page shows no numbers.
var ledger = revenue.Store{Name: "revenue-dashboard"}

var _ = app.Function("sync_revenue", func(ctx context.Context, _ lazycloud.None) (revenue.Ledger, error) {
	fetch := func(ctx context.Context, since time.Time) ([]revenue.Transaction, error) {
		return stripe.Transactions(ctx, os.Getenv(stripeAPIKey.Name), since)
	}
	return revenue.Refresh(ctx, ledger, time.Now().UTC(), fetch)
}, lazycloud.FunctionOptions{
	Cron:       fmt.Sprintf("*/%d * * * *", revenue.SyncMinutes),
	CPU:        0.25,
	Memory:     "256Mi",
	Timeout:    5 * time.Minute,
	Retries:    new(2),
	RetryDelay: 30 * time.Second,
	Secrets:    []string{stripeAPIKey.Name},
})

var _ = app.Web("dashboard", web.New(loadLedger), lazycloud.WebOptions{
	CPU:         0.25,
	Memory:      "256Mi",
	Concurrency: 8,
	KeepWarm:    new(time.Minute),
})

func loadLedger(ctx context.Context) (revenue.Ledger, error) {
	return revenue.Load(ctx, ledger)
}

func main() {
	lazycloud.Main(run, app)
}

func run(ctx context.Context) error {
	switch strings.Join(os.Args[1:], " ") {
	case "configure":
		return configure(ctx)
	case "delete-ledger":
		return ledger.Delete(ctx)
	}
	return errors.New("usage: go run . configure | delete-ledger")
}
