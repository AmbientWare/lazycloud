package storage_test

import (
	"log/slog"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/billing"
)

func TestArtifactSummaryShowsTheMeteredCost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, `{}`)
	saveArtifact(t, f, f.task(), "report.bin", "application/octet-stream", make([]byte, 1<<20))
	if _, err := f.pool.Exec(ctx, "update artifacts set stored_at = now() - interval '3 hours'"); err != nil {
		t.Fatal(err)
	}
	before, err := f.storage.ArtifactSummary(ctx, f.ws)
	if err != nil || before.AccruedNanos != 0 || before.EstimatedMonthlyNanos <= 0 {
		t.Fatalf("summary before metering: %+v %v", before, err)
	}
	if _, err := billing.NewBilling(f.pool, billing.Config{SessionPool: f.pool}, slog.New(slog.DiscardHandler)).Meter(ctx); err != nil {
		t.Fatal(err)
	}
	var priced int64
	if err := f.pool.QueryRow(ctx, "select coalesce(sum(cost_nanos), 0)::bigint from ledger_entries where source_kind = 'artifacts'").Scan(&priced); err != nil || priced == 0 {
		t.Fatalf("metering priced %d for three hours of artifact storage: %v", priced, err)
	}
	after, err := f.storage.ArtifactSummary(ctx, f.ws)
	if err != nil {
		t.Fatal(err)
	}
	var metered int64
	if err := f.pool.QueryRow(ctx, "select coalesce(sum(cost_nanos), 0)::bigint from ledger_entries where source_kind = 'artifacts' and started_at >= $1", after.AccruedSince).Scan(&metered); err != nil {
		t.Fatal(err)
	}
	if after.AccruedNanos != metered || after.EstimatedMonthlyNanos != before.EstimatedMonthlyNanos {
		t.Fatalf("summary after metering %+v, want %d accrued", after, metered)
	}
}
