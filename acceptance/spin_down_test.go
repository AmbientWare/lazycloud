//go:build hostruntime

package acceptance

import (
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const spinDownApp = `
from pathlib import Path

HITS = Path("/volumes/data/hits")


def hits() -> int:
    count = int(HITS.read_text()) + 1 if HITS.exists() else 1
    HITS.write_text(str(count))
    return count


def nightly() -> str:
    return "ran"
`

func TestAPlatformStoppedOvernightComesBackWithItsDeploymentsVolumesAndSchedules(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	ctx := t.Context()
	source := p.upload(map[string]string{"app.py": spinDownApp})
	endpoint := endpointSpec(source, "hits", "app:hits", "/")
	endpoint.Volumes = &[]apitypes.VolumeMountSpec{{Name: "data"}}
	keepWarm := 600
	endpoint.KeepWarmSeconds = &keepWarm
	nightly := spec("nightly", "app:nightly", source, nil)
	nightly.Cron = new("0 3 * * *")
	p.deploy("overnight", endpoint, nightly)
	if status, _, body := p.call(http.MethodGet, p.describe("overnight", apitypes.WorkloadKindEndpoint, "hits").Url, ""); status != http.StatusOK || body != "1" {
		t.Fatalf("request before the spin-down: %d %s", status, body)
	}
	var first uuid.UUID
	if err := p.pool.QueryRow(ctx, "select id from hosts where state = 'online'").Scan(&first); err != nil {
		t.Fatal(err)
	}
	function, err := p.control.FindWorkload(ctx, p.workspace.ID, control.WorkloadRef{App: "overnight", Kind: apitypes.WorkloadKindFunction, Name: "nightly"})
	if err != nil {
		t.Fatal(err)
	}

	p.stop()
	if _, err := p.pool.Exec(ctx, "update schedules set next_fire_at = now() - interval '3 days' where workload_id = $1", uuid.UUID(function)); err != nil {
		t.Fatal(err)
	}
	p = p.restart()
	p.awaitHost(first)
	dbtest.Exec(t, p.pool, `
with serving as (insert into server_heartbeats (server_id, serving_since, seen_at) values (gen_random_uuid(), now() - interval '1 hour', now()))
update hosts set last_seen_at = now() - interval '1 hour' where id = $1`, first)
	if err := p.execution.ReleaseLostHosts(ctx, p.logger); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := p.pool.QueryRow(ctx, "select state from hosts where id = $1", first).Scan(&state); err != nil || state != "lost" {
		t.Fatalf("the terminated host is %q (%v), want lost", state, err)
	}
	if status, _, body := p.call(http.MethodGet, p.describe("overnight", apitypes.WorkloadKindEndpoint, "hits").Url, ""); status != http.StatusOK || body != "2" {
		t.Fatalf("request after the spin-up: %d %s; want the count the volume held before plus one", status, body)
	}

	for range 2 {
		if err := p.schedules.Fire(ctx, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
	}
	scheduled := func(status string) int {
		var n int
		if err := p.pool.QueryRow(ctx, "select count(*) from tasks where workload_id = $1 and scheduled_for is not null and ($2::text = '' or status::text = $2)",
			uuid.UUID(function), status).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := scheduled(""); n != 1 {
		t.Fatalf("the missed nightly schedule admitted %d tasks after the spin-up, want 1", n)
	}
	testkit.Eventually(t, "the nightly task to run on the new host", func() bool { return scheduled("succeeded") == 1 })
}
