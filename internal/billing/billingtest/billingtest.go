// Package billingtest runs billing's metering pass for other owners' tests.
package billingtest

import (
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/billing"
)

// Meter runs one metering pass over pool's database and fails t if it errs.
func Meter(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := billing.NewBilling(pool, billing.Config{SessionPool: pool}, slog.New(slog.DiscardHandler)).Meter(t.Context()); err != nil {
		t.Fatal(err)
	}
}
