package compute_test

import (
	"encoding/json"
	"log/slog"
	"regexp"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/scheduling"
)

const gib = int64(1) << 30

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

type owners struct {
	pool       *pgxpool.Pool
	compute    *compute.Compute
	execution  *execution.Execution
	scheduling *scheduling.Scheduling
}

func newOwners(t *testing.T, config compute.Config) owners {
	t.Helper()
	pool := dbtest.New(t)
	config.SessionPool = pool
	e := execution.NewExecution(pool)
	o := owners{
		pool: pool, compute: compute.NewCompute(pool, e, config), execution: e,
		scheduling: scheduling.NewScheduling(pool, e, discard()),
	}
	platform := map[string]compute.Network{}
	for _, region := range config.Fleet.Regions {
		if n, ok := fleetNetworks()[region]; ok {
			platform[region] = n
		}
	}
	setNetworks(t, o, "platform", platform)
	return o
}

func setNetworks(t *testing.T, o owners, owner string, networks map[string]compute.Network) {
	t.Helper()
	dbtest.Exec(t, o.pool, "delete from fleet_networks where owner = $1", owner)
	for region, n := range networks {
		raw, err := json.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, o.pool, "insert into fleet_networks (owner, region, network, checked_at) values ($1, $2, $3, now())", owner, region, raw)
	}
}

func newUser(t *testing.T, pool *pgxpool.Pool, email string) identity.UserID {
	t.Helper()
	user := dbtest.One[uuid.UUID](t, pool, "insert into users (email) values ($1) returning id", email)
	dbtest.Waive(t, pool, user)
	return identity.UserID(user)
}

func newWorkspace(t *testing.T, pool *pgxpool.Pool, name string, owner identity.UserID) uuid.UUID {
	t.Helper()
	id := dbtest.NewWorkspace(t, pool, name)
	dbtest.Exec(t, pool, "insert into workspace_members (workspace_id, user_id, role) values ($1, $2, 'owner')", id, uuid.UUID(owner))
	return id
}

func used(t *testing.T, o owners) {
	t.Helper()
	newWorkspace(t, o.pool, "used", newUser(t, o.pool, "used@example.com"))
}

func newRelease(t *testing.T, pool *pgxpool.Pool, workspace uuid.UUID, spec string) uuid.UUID {
	t.Helper()
	return deploy(t, pool, workspace, "app_"+uuid.NewString()[:8], spec)
}

func deploy(t *testing.T, pool *pgxpool.Pool, workspace uuid.UUID, app, spec string) uuid.UUID {
	t.Helper()
	release := dbtest.One[uuid.UUID](t, pool, `
with app as (insert into apps (workspace_id, name, state) values ($1, $2, 'active') returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, $3::jsonb, sha256('spec'), sha256('src') from wl returning id, workload_id)
select id from rel`, workspace, app, spec)
	dbtest.Exec(t, pool, "update workloads set active_release_id = $1, next_version = 2 where id = (select workload_id from releases where id = $1)", release)
	return release
}

func pendingContainer(t *testing.T, pool *pgxpool.Pool, workspace, release uuid.UUID, cpu, memory int64) uuid.UUID {
	t.Helper()
	return dbtest.One[uuid.UUID](t, pool, `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, gpu_count)
select $1, $2, workload_id, 'pending', 1, $3, $4, release_gpus(spec) from releases where id = $2 returning id`, workspace, release, cpu, memory)
}

func pendingRestore(t *testing.T, pool *pgxpool.Pool, workspace, release uuid.UUID, processor cpu.Processor) uuid.UUID {
	t.Helper()
	return dbtest.One[uuid.UUID](t, pool, `
with taken as (insert into memory_snapshots (workspace_id, release_id, state, size_bytes, sha256, finished_at, processor)
               values ($1, $2, 'available', 1, repeat('a', 64), now(), nullif($3, '')) returning id)
update containers set snapshot_id = taken.id from taken where containers.id = $4 returning containers.id`,
		workspace, release, string(processor), pendingContainer(t, pool, workspace, release, 1000, gib))
}

type work struct {
	container uuid.UUID
	task      uuid.UUID
	attempt   uuid.UUID
}

func runningAttempt(t *testing.T, pool *pgxpool.Pool, workspace, release uuid.UUID, host compute.HostID) work {
	t.Helper()
	var w work
	err := pool.QueryRow(t.Context(), `
with ctr as (insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
             values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1 << 28, now(), now()) returning id),
     task as (insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, started_at)
              select $1, r.workload_id, r.id, 'running', 1, 2, now() from releases r where r.id = $2 returning id),
     att as (insert into attempts (task_id, number, container_id, state, deadline_at)
             select task.id, 1, ctr.id, 'running', now() + interval '1 hour' from task, ctr returning id)
select ctr.id, task.id, att.id from ctr, task, att`, workspace, release, uuid.UUID(host)).Scan(&w.container, &w.task, &w.attempt)
	if err != nil {
		t.Fatalf("insert running attempt: %v", err)
	}
	dbtest.Exec(t, pool, "update tasks set current_attempt_id = $1 where id = $2", w.attempt, w.task)
	return w
}

func assertRetried(t *testing.T, pool *pgxpool.Pool, w work) {
	t.Helper()
	var container, reason, attempt, task string
	var preempted bool
	err := pool.QueryRow(t.Context(), `
select c.state, coalesce(c.stop_reason, ''), a.state, t.status, a.preempted
from attempts a join containers c on c.id = a.container_id join tasks t on t.id = a.task_id
where a.id = $1`, w.attempt).Scan(&container, &reason, &attempt, &task, &preempted)
	if err != nil {
		t.Fatal(err)
	}
	if container != "stopped" || reason != "host_lost" || attempt != "lost" || !preempted || task != "queued" {
		t.Fatalf("container %s (%s), attempt %s (preempted %v), task %s; want stopped (host_lost), lost to preemption, queued for a retry",
			container, reason, attempt, preempted, task)
	}
}

func hostPhase(t *testing.T, pool *pgxpool.Pool, host compute.HostID) (phase string, failure *string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "select phase, failure from hosts where id = $1", uuid.UUID(host)).Scan(&phase, &failure); err != nil {
		t.Fatal(err)
	}
	return phase, failure
}

func containerHost(t *testing.T, pool *pgxpool.Pool, container uuid.UUID) *uuid.UUID {
	t.Helper()
	return dbtest.One[*uuid.UUID](t, pool, "select host_id from containers where id = $1", container)
}

func place(t *testing.T, o owners) int {
	t.Helper()
	const assigned = "select count(*) from containers where assigned_at is not null"
	before := dbtest.One[int](t, o.pool, assigned)
	if _, err := o.scheduling.Place(t.Context()); err != nil {
		t.Fatalf("place: %v", err)
	}
	return dbtest.One[int](t, o.pool, assigned) - before
}

func publish(t *testing.T, c *compute.Compute) compute.AgentRelease {
	t.Helper()
	release := compute.AgentRelease{Version: "1.0.0", SHA256: map[string]string{
		"amd64": "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1",
		"arm64": "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2",
	}}
	if err := c.PublishAgentRelease(t.Context(), release); err != nil {
		t.Fatal(err)
	}
	return release
}

var joinTokenPattern = regexp.MustCompile(`--join-token (\S+)`)

func openSession(t *testing.T, o owners, host compute.HostID, open compute.SessionOpen) {
	t.Helper()
	if _, err := o.compute.OpenSession(t.Context(), host, open); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, o.pool, "update hosts set last_seen_at = now() + interval '1 hour' where id = $1", uuid.UUID(host))
}

func joinToken(t *testing.T, cmd compute.JoinCommand) string {
	t.Helper()
	m := joinTokenPattern.FindStringSubmatch(cmd.Command)
	if m == nil {
		t.Fatalf("join command has no join token: %s", cmd.Command)
	}
	return m[1]
}
