package compute

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func addContainers(t *testing.T, pool *pgxpool.Pool, host HostID, states []string, history int) {
	t.Helper()
	dbtest.Exec(t, pool, `
with ws as (insert into workspaces (name) values ('ws-' || substr(md5(random()::text), 1, 8)) returning id),
     app as (insert into apps (workspace_id, name, state) select id, 'app', 'active' from ws returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{}', sha256('spec'), sha256('src') from wl returning id, workload_id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
select ws.id, rel.id, rel.workload_id, s.state, $1, 1, 1000, 1::bigint << 30
from ws, rel, (select unnest($2::text[]) as state union all select 'stopped' from generate_series(1, $3)) s`,
		uuid.UUID(host), states, history)
	dbtest.Exec(t, pool, "analyze")
}

func capacity(t *testing.T, pool *pgxpool.Pool) []HostCapacity {
	t.Helper()
	var hosts []HostCapacity
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		var err error
		hosts, err = AvailableCapacity(t.Context(), tx)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return hosts
}

func TestAvailableCapacitySubtractsLiveContainers(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	host := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib})
	NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	addContainers(t, pool, host, []string{"starting", "ready", "draining"}, 10_000)

	hosts := capacity(t, pool)
	if len(hosts) != 1 || hosts[0].Host != host {
		t.Fatalf("hosts %v; want only the host that reported within the liveness timeout", hosts)
	}
	if hosts[0].FreeCPUMillis != 1000 || hosts[0].FreeMemoryBytes != 1<<30 {
		t.Fatalf("free %d millicores, %d bytes; want the host minus three live containers", hosts[0].FreeCPUMillis, hosts[0].FreeMemoryBytes)
	}

	var lines []string
	rows, err := pool.Query(t.Context(), "explain (analyze, buffers, costs off) "+availableCapacity, LivenessTimeout.Seconds())
	if err != nil {
		t.Fatal(err)
	}
	if lines, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	if strings.Contains(plan, "Seq Scan on containers") {
		t.Fatalf("capacity reads stopped containers:\n%s", plan)
	}
	t.Logf("capacity with 10000 stopped containers: %s", lines[len(lines)-1])
}

func TestMarkLostKeepsAHostThatReportedAfterTheScan(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	host := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	stale, err := StaleHosts(t.Context(), pool, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 1 || stale[0].ID != host {
		t.Fatalf("stale hosts %v, want the silent host", stale)
	}
	dbtest.Exec(t, pool, "update hosts set last_seen_at = now() where id = $1", uuid.UUID(host))

	var marked bool
	err = pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		marked, err = MarkLost(t.Context(), tx, host)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if marked {
		t.Fatal("a host that reported again was marked lost")
	}
}

func TestASleepingReserveIsNotLost(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	silent := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	stopping := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	stopped := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	resuming := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: 3 * time.Hour})
	dbtest.Exec(t, pool, "update hosts set phase = 'stopping', reserve_mode = 'hibernate' where id = $1", uuid.UUID(stopping))
	dbtest.Exec(t, pool, "update hosts set phase = 'stopped', reserve_mode = 'stop' where id = $1", uuid.UUID(stopped))
	dbtest.Exec(t, pool, "update hosts set phase = 'resuming' where id = $1", uuid.UUID(resuming))
	stale, err := StaleHosts(t.Context(), pool, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 1 || stale[0].ID != silent {
		t.Fatalf("stale hosts %v, want only the silent serving host", stale)
	}
	dbtest.Exec(t, pool, "update hosts set phase = 'stopping', reserve_mode = 'stop' where id = $1", uuid.UUID(silent))
	err = pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for _, host := range []HostID{silent, stopping, stopped, resuming} {
			marked, err := MarkLost(t.Context(), tx, host)
			if err != nil {
				return err
			}
			if marked {
				return fmt.Errorf("sleeping reserve %s marked lost", host)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGPUWorkEvictsPackedWorkOnlyWhereNoHostHasRoom(t *testing.T) {
	t.Parallel()
	gpuHost := func(id byte, freeCPU cpu.Millis, packed FleetCapacity) HostCapacity {
		return HostCapacity{
			Host: HostID{id}, Kind: KindPlatform, Provider: ProviderAWS, Market: MarketSpot, GPUType: "T4", GPUCount: 2,
			CPUMillis: 8000, MemoryBytes: 32 * gib, FreeCPUMillis: freeCPU, FreeMemoryBytes: 16 * gib, FreeGPUs: 1, Packed: packed,
		}
	}
	retried := gpuHost(1, 500, cpuGiB(2000, 2))
	roomy := gpuHost(2, 6000, FleetCapacity{})
	gpu := Requirement{Preemptible: true, GPUs: []string{"T4"}, GPUCount: 1, CPUMillis: 2000, MemoryBytes: 4 * gib}
	if i := ChooseHost([]HostCapacity{retried, roomy}, gpu, FleetCapacity{}); i != 1 {
		t.Fatalf("GPU work went to host %d, want the host it need not evict from", i)
	}
	if i := ChooseHost([]HostCapacity{retried}, gpu, FleetCapacity{}); i != 0 {
		t.Fatalf("GPU work went to host %d, want the packed host, evicting, when no other fits", i)
	}
}

func TestSpotWorkKeepsItsOwnAccountsFloor(t *testing.T) {
	t.Parallel()
	connection := uuid.New()
	floorHost := func(id byte, owner *uuid.UUID) HostCapacity {
		return HostCapacity{
			Host: HostID{id}, Kind: KindPlatform, Connection: owner, Provider: ProviderAWS, Market: MarketOnDemand,
			CPUMillis: 2000, MemoryBytes: 8 * gib, FreeCPUMillis: 2000, FreeMemoryBytes: 8 * gib,
		}
	}
	platform, connected := floorHost(1, nil), floorHost(2, &connection)
	connected.Kind = KindConnection
	floor := cpuGiB(1000, 4)
	spot := Requirement{Preemptible: true, CPUMillis: 1500, MemoryBytes: 6 * gib}
	if i := ChooseHost([]HostCapacity{platform, connected}, spot, floor); i != -1 {
		t.Fatalf("Spot work went to host %d, want the platform's only floor host kept free", i)
	}
}
