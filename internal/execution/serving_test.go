package execution

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// Only the active release keeps containers warm. A release a deploy replaced
// follows the requests still on it: once they end its container drains,
// however much of its keep-warm window an edge still publishes.
func TestOnlyTheActiveReleaseKeepsAContainerWarm(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	replaced := deployedWorkload(t, pool, "shop", "endpoint", "web", `{"kind": "endpoint", "http": {}, "keep_warm_seconds": 300}`)
	active := replaced
	if err := pool.QueryRow(t.Context(), `
with next as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
              select workload_id, 2, spec, sha256('v2'), source_sha256 from releases where id = $1 returning id, workload_id),
     activated as (update workloads w set active_release_id = next.id from next where w.id = next.workload_id)
select id from next`, replaced.release).Scan(&active.release); err != nil {
		t.Fatal(err)
	}
	host := newHost(t, pool)
	old, current := readyContainer(t, pool, replaced, host, time.Minute), readyContainer(t, pool, active, host, time.Minute)

	keptWarm := []EndpointLoad{{Release: replaced.release, WindowPeak: 1}, {Release: active.release, WindowPeak: 1}}
	if err := e.PublishEndpointLoads(t.Context(), uuid.New(), keptWarm, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PlanServing(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if state := containerState(t, pool, old); state != ContainerDraining {
		t.Fatalf("the replaced release's container with no request on it is %s; want it draining, not kept for keep_warm", state)
	}
	if state := containerState(t, pool, current); state != ContainerReady {
		t.Fatalf("the active release's container within its keep-warm window is %s; want ready", state)
	}
}
