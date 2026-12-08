package compute

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func addContainers(t *testing.T, pool *pgxpool.Pool, host HostID, states []string) {
	t.Helper()
	dbtest.Exec(t, pool, `
with ws as (insert into workspaces (name) values ('ws-' || substr(md5(random()::text), 1, 8)) returning id),
     app as (insert into apps (workspace_id, name, state) select id, 'app', 'active' from ws returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{}', sha256('spec'), sha256('src') from wl returning id, workload_id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
select ws.id, rel.id, rel.workload_id, s.state, $1, 1, 1000, 1::bigint << 30
from ws, rel, unnest($2::text[]) as s(state)`,
		uuid.UUID(host), states)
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
	addContainers(t, pool, host, []string{"starting", "ready", "draining", "stopped", "stopped"})

	hosts := capacity(t, pool)
	if len(hosts) != 1 || hosts[0].Host != host {
		t.Fatalf("hosts %v; want only the host that reported within the liveness timeout", hosts)
	}
	if hosts[0].FreeCPUMillis != 1000 || hosts[0].FreeMemoryBytes != 1<<30 {
		t.Fatalf("free %d millicores, %d bytes; want the host minus three live containers", hosts[0].FreeCPUMillis, hosts[0].FreeMemoryBytes)
	}

}

func TestMarkLostKeepsAHostThatReportedAfterTheScan(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	host := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	stopping := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	stopped := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: time.Minute})
	resuming := NewTestHost(t, pool, TestHost{CPU: 4000, Memory: 4 * gib, SeenAgo: 3 * time.Hour})
	dbtest.Exec(t, pool, "update hosts set phase = 'stopping', reserve_mode = 'hibernate' where id = $1", uuid.UUID(stopping))
	dbtest.Exec(t, pool, "update hosts set phase = 'stopped', reserve_mode = 'stop' where id = $1", uuid.UUID(stopped))
	dbtest.Exec(t, pool, "update hosts set phase = 'resuming' where id = $1", uuid.UUID(resuming))
	dbtest.ServingServer(t, pool)
	stale, err := StaleHosts(t.Context(), pool, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 1 || stale[0].ID != host {
		t.Fatalf("stale hosts %v, want only the silent serving host", stale)
	}
	dbtest.Exec(t, pool, "update hosts set last_seen_at = now() where id = $1", uuid.UUID(host))

	err = pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for name, id := range map[string]HostID{"host that reported again": host, "stopping reserve": stopping, "stopped reserve": stopped, "resuming reserve": resuming} {
			marked, err := MarkLost(t.Context(), tx, id)
			if err != nil {
				return err
			}
			if marked {
				return fmt.Errorf("%s was marked lost", name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestADatabaseHostTakesOnlyItsDatabaseAndADatabaseOnlyItsHost(t *testing.T) {
	t.Parallel()
	orders, billing := uuid.New(), uuid.New()
	host := func(database *uuid.UUID) HostCapacity {
		return HostCapacity{
			Host: HostID{1}, Kind: KindPlatform, Provider: ProviderAWS, Market: MarketOnDemand, Database: database,
			CPUMillis: 4000, MemoryBytes: 16 * gib, FreeCPUMillis: 4000, FreeMemoryBytes: 16 * gib, FreeDiskSlots: 2,
		}
	}
	work := func(database *uuid.UUID) Requirement {
		return Requirement{CPUMillis: 1000, MemoryBytes: gib, Database: database}
	}
	sized := func(database *uuid.UUID) Requirement {
		whole := host(database)
		return Requirement{CPUMillis: whole.CPUMillis, MemoryBytes: whole.MemoryBytes + gib/2, Database: database}
	}
	busy := func(database *uuid.UUID) HostCapacity {
		h := host(database)
		h.FreeCPUMillis, h.FreeMemoryBytes = 0, 0
		return h
	}
	for _, c := range []struct {
		name string
		host HostCapacity
		work Requirement
		want bool
	}{
		{"a database's host takes its database", host(&orders), work(&orders), true},
		{"a database's host refuses another database", host(&orders), work(&billing), false},
		{"a database's host refuses other work it has room for", host(&orders), work(nil), false},
		{"another host refuses a database it has room for", host(nil), work(&orders), false},
		{"another host takes other work", host(nil), work(nil), true},
		{"a database's host that reported less than the size takes its database", host(&orders), sized(&orders), true},
		{"a database's host that runs a container takes no second one", busy(&orders), sized(&orders), false},
		{"another host that is smaller than other work refuses it", host(nil), sized(nil), false},
	} {
		if got := c.host.Fits(c.work); got != c.want {
			t.Errorf("%s: fits %v, want %v", c.name, got, c.want)
		}
		if chosen := ChooseHost([]HostCapacity{c.host}, c.work, FleetCapacity{}) == 0; chosen != c.want {
			t.Errorf("%s: chosen %v, want %v", c.name, chosen, c.want)
		}
	}
}

func TestChooseHostEvictsOnlyWhereNoHostHasRoomAndKeepsTheFloor(t *testing.T) {
	t.Parallel()
	gpuHost := func(id byte, freeCPU cpu.Millis, packed FleetCapacity) HostCapacity {
		return HostCapacity{
			Host: HostID{id}, Kind: KindPlatform, Provider: ProviderAWS, Market: MarketSpot, GPUType: "T4", GPUCount: 2,
			CPUMillis: 8000, MemoryBytes: 32 * gib, FreeCPUMillis: freeCPU, FreeMemoryBytes: 16 * gib, FreeGPUs: 1, Packed: packed,
		}
	}
	connection := uuid.New()
	floorHost := func(id byte, kind HostKind, owner *uuid.UUID) HostCapacity {
		return HostCapacity{
			Host: HostID{id}, Kind: kind, Connection: owner, Provider: ProviderAWS, Market: MarketOnDemand,
			CPUMillis: 2000, MemoryBytes: 8 * gib, FreeCPUMillis: 2000, FreeMemoryBytes: 8 * gib,
		}
	}
	packed := gpuHost(1, 500, cpuGiB(2000, 2))
	roomy := gpuHost(2, 6000, FleetCapacity{})
	gpu := Requirement{Preemptible: true, GPUs: []string{"T4"}, GPUCount: 1, CPUMillis: 2000, MemoryBytes: 4 * gib}
	spot := Requirement{Preemptible: true, CPUMillis: 1500, MemoryBytes: 6 * gib}
	for _, c := range []struct {
		name  string
		hosts []HostCapacity
		work  Requirement
		floor FleetCapacity
		want  int
	}{
		{"GPU work takes the host it need not evict from", []HostCapacity{packed, roomy}, gpu, FleetCapacity{}, 1},
		{"GPU work evicts from the packed host when no other fits", []HostCapacity{packed}, gpu, FleetCapacity{}, 0},
		{"Spot work leaves the platform's only floor host free, whatever a connected account runs",
			[]HostCapacity{floorHost(1, KindPlatform, nil), floorHost(2, KindConnection, &connection)}, spot, cpuGiB(1000, 4), -1},
	} {
		if got := ChooseHost(c.hosts, c.work, c.floor); got != c.want {
			t.Errorf("%s: chose host %d, want %d", c.name, got, c.want)
		}
	}
}
