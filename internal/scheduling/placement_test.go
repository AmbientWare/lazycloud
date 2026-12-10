package scheduling

import (
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
)

func newScheduling(pool *pgxpool.Pool) *Scheduling {
	return NewScheduling(pool, execution.NewExecution(pool), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

type release struct{ workspace, id uuid.UUID }

func newRelease(t testing.TB, pool *pgxpool.Pool) release {
	t.Helper()
	var r release
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ('ws-' || substr(md5(random()::text), 1, 8)) returning id),
     app as (insert into apps (workspace_id, name, state) select id, 'app', 'active' from ws returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{}', sha256('spec'), sha256('src') from wl returning id)
select ws.id, rel.id from ws, rel`).Scan(&r.workspace, &r.id)
	if err != nil {
		t.Fatalf("insert release: %v", err)
	}
	dbtest.OwnWorkspaces(t, pool)
	return r
}

func pendingContainer(t testing.TB, pool *pgxpool.Pool, r release, cpu, memory int64, age time.Duration) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at)
values ($1, $2, (select workload_id from releases where id = $2), 'pending', 1, $3, $4, now() - make_interval(secs => $5)) returning id`,
		r.workspace, r.id, cpu, memory, age.Seconds()).Scan(&id)
	if err != nil {
		t.Fatalf("insert container: %v", err)
	}
	return id
}

func place(t testing.TB, s *Scheduling) int {
	t.Helper()
	assigned := func() int {
		var n int
		if err := s.pool.QueryRow(t.Context(), "select count(*) from containers where assigned_at is not null").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := assigned()
	if _, err := s.Place(t.Context()); err != nil {
		t.Fatalf("place: %v", err)
	}
	return assigned() - before
}

const gib = 1 << 30

func TestPlacementRoundRobinsWorkspacesAndLeavesShortfallPending(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	s := newScheduling(pool)
	host := dbtest.NewHost(t, pool, 4000, 8*gib)
	silent := dbtest.NewHost(t, pool, 64000, 64*gib)
	dbtest.Exec(t, pool, "update hosts set last_seen_at = now() - interval '1 minute' where id = $1", silent)
	busy, quiet := newRelease(t, pool), newRelease(t, pool)
	var busyIDs, quietIDs []uuid.UUID
	for i := range 4 {
		busyIDs = append(busyIDs, pendingContainer(t, pool, busy, 1000, gib, time.Duration(10-i)*time.Minute))
	}
	for i := range 2 {
		quietIDs = append(quietIDs, pendingContainer(t, pool, quiet, 1000, gib, time.Duration(2-i)*time.Minute))
	}

	if n := place(t, s); n != 4 {
		t.Fatalf("assigned %d, want 4 (the live host's capacity)", n)
	}
	want := map[uuid.UUID]bool{busyIDs[0]: true, busyIDs[1]: true, quietIDs[0]: true, quietIDs[1]: true}
	rows, err := pool.Query(t.Context(), "select id, state, host_id from containers")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var state string
		var assigned *uuid.UUID
		if err := rows.Scan(&id, &state, &assigned); err != nil {
			t.Fatal(err)
		}
		switch {
		case want[id] && (state != "starting" || assigned == nil || *assigned != host):
			t.Errorf("container %s is %s on %v, want starting on the live host", id, state, assigned)
		case !want[id] && state != "pending":
			t.Errorf("container %s is %s; later turns of the busy workspace stay pending", id, state)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestDisksReturnToTheirWarmHostWithinItsSlots(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	s := newScheduling(pool)
	tight := dbtest.NewHost(t, pool, 2000, 2*gib)
	warm := dbtest.NewHost(t, pool, 8000, 8*gib)
	dbtest.Exec(t, pool, "update hosts set disk_slots = 1")
	r := newRelease(t, pool)
	dbtest.Exec(t, pool, `update releases set spec = '{"disks":[{"name":"root","size_bytes":1073741824,"mount_path":"/"}]}' where id = $1`, r.id)
	var holder uuid.UUID
	if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, host_id, stop_reason, stopped_at)
values ($1, $2, (select workload_id from releases where id = $2), 'stopped', 1, 1000, $3, $4, 'stopped', now()) returning id`, r.workspace, r.id, gib, warm).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, pool, `insert into disks (workspace_id, name, size_bytes, holder_container_id, lease_token, released_at)
values ($1, 'root', 1073741824, $2, '\x00', now() - interval '1 minute')`, r.workspace, holder)
	first := pendingContainer(t, pool, r, 1000, gib, 2*time.Minute)
	second := pendingContainer(t, pool, r, 1000, gib, time.Minute)
	third := pendingContainer(t, pool, r, 1000, gib, 0)

	if n := place(t, s); n != 2 {
		t.Fatalf("assigned %d, want one per host's disk slot", n)
	}
	for id, want := range map[uuid.UUID]*uuid.UUID{first: &warm, second: &tight, third: nil} {
		var host *uuid.UUID
		if err := pool.QueryRow(t.Context(), "select host_id from containers where id = $1", id).Scan(&host); err != nil {
			t.Fatal(err)
		}
		if (host == nil) != (want == nil) || host != nil && *host != *want {
			t.Errorf("container %s went to %v, want %v", id, host, want)
		}
	}
}

func TestVolumesPlaceWorkInTheirBucketsRegion(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	s := newScheduling(pool)
	west := dbtest.NewHost(t, pool, 5000, 5*gib)
	east := dbtest.NewHost(t, pool, 8000, 8*gib)
	dbtest.Exec(t, pool, "update hosts set region = 'us-west-2', provider = 'aws', market = 'spot', gpu_type = 'T4', gpu_count = 1 where id = $1", west)
	dbtest.Exec(t, pool, "update hosts set region = 'us-east-1', market = 'spot' where id = $1", east)
	mounts, plain, gpu := newRelease(t, pool), newRelease(t, pool), newRelease(t, pool)
	dbtest.Exec(t, pool, `update releases set spec = '{"kind": "function", "volumes":[{"name":"models","mount_path":"/models"}]}' where id = $1`, mounts.id)
	dbtest.Exec(t, pool, `update releases set spec = '{"kind": "function"}' where id = $1`, plain.id)
	dbtest.Exec(t, pool, `update releases set spec = '{"kind": "function", "resources": {"gpu": ["T4"]}}' where id = $1`, gpu.id)
	dbtest.Exec(t, pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, gpu_count, assigned_at, ready_at)
values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1 << 30, 1, now(), now())`, gpu.workspace, gpu.id, west)
	dbtest.Exec(t, pool, "insert into workspace_buckets (workspace_id, bucket, region) select id, 'ws-' || id, 'us-east-1' from workspaces where id = $1", mounts.workspace)
	dbtest.Exec(t, pool, "insert into volumes (workspace_id, name, size_bytes) values ($1, 'models', 16000000000)", mounts.workspace)
	reads := pendingContainer(t, pool, mounts, 2000, gib, time.Minute)
	other := pendingContainer(t, pool, plain, 2000, gib, time.Minute)

	if n := place(t, s); n != 2 {
		t.Fatalf("assigned %d, want 2", n)
	}
	for id, want := range map[uuid.UUID]uuid.UUID{reads: east, other: west} {
		var host *uuid.UUID
		if err := pool.QueryRow(t.Context(), "select host_id from containers where id = $1", id).Scan(&host); err != nil {
			t.Fatal(err)
		}
		if host == nil || *host != want {
			t.Errorf("container %s went to %v, want %v", id, host, want)
		}
	}
}

func TestSpotTolerantWorkBorrowsOnDemandRoomLast(t *testing.T) {
	t.Parallel()
	host := func(market compute.Market, freeCPU cpu.Millis) compute.HostCapacity {
		return compute.HostCapacity{Host: compute.HostID(uuid.New()), Kind: compute.KindPlatform, Market: market,
			CPUMillis: 4000, MemoryBytes: 16 * gib, FreeCPUMillis: freeCPU, FreeMemoryBytes: 16 * gib}
	}
	work := func(cpus cpu.Millis, tolerant bool) PendingContainersRow {
		return PendingContainersRow{ID: uuid.New(), CpuMillis: cpus, MemoryBytes: gib, Preemptible: tolerant}
	}
	onDemand, spot := host(compute.MarketOnDemand, 1000), host(compute.MarketSpot, 4000)
	diskOn := func(h compute.HostCapacity) PendingContainersRow {
		w := work(1000, true)
		w.WarmDiskHost = (*uuid.UUID)(&h.Host)
		return w
	}
	unpriced := func(freeCPU cpu.Millis) compute.HostCapacity {
		return compute.HostCapacity{Host: compute.HostID(uuid.New()), Kind: compute.KindPlatform,
			CPUMillis: 8000, MemoryBytes: 8 * gib, FreeCPUMillis: freeCPU, FreeMemoryBytes: 8 * gib}
	}
	bought, full := unpriced(2000), unpriced(1000)
	boughtFor := func(h compute.HostCapacity) PendingContainersRow {
		w := work(2000, false)
		w.Bought = (*uuid.UUID)(&h.Host)
		return w
	}
	for _, c := range []struct {
		name    string
		hosts   []compute.HostCapacity
		pending []PendingContainersRow
		want    []int
	}{
		{"the tightest fit, and nowhere when nothing fits", []compute.HostCapacity{unpriced(8000), unpriced(2000)},
			[]PendingContainersRow{work(2000, false), work(2000, false), work(9000, false)}, []int{1, 0, -1}},
		{"the host bought for it, ahead of earlier work", []compute.HostCapacity{unpriced(8000), bought},
			[]PendingContainersRow{work(2000, false), boughtFor(bought)}, []int{0, 1}},
		{"another host once the bought one is full", []compute.HostCapacity{unpriced(8000), full},
			[]PendingContainersRow{boughtFor(full)}, []int{0}},
		{"a Spot host before a tighter on-demand one", []compute.HostCapacity{host(compute.MarketOnDemand, 2000), host(compute.MarketSpot, 4000)},
			[]PendingContainersRow{work(1000, true)}, []int{1}},
		{"no borrowing the last free floor", []compute.HostCapacity{host(compute.MarketOnDemand, 1000)},
			[]PendingContainersRow{work(1000, true)}, []int{-1}},
		{"borrowing while another host keeps the floor", []compute.HostCapacity{host(compute.MarketOnDemand, 1000), host(compute.MarketOnDemand, 1000)},
			[]PendingContainersRow{work(1000, true), work(1000, true)}, []int{0, -1}},
		{"work that cannot run on Spot first", []compute.HostCapacity{host(compute.MarketOnDemand, 2000)},
			[]PendingContainersRow{work(1000, true), work(2000, false)}, []int{-1, 0}},
		{"a disk's host before a tighter one", []compute.HostCapacity{host(compute.MarketSpot, 2000), spot},
			[]PendingContainersRow{diskOn(spot)}, []int{1}},
		{"no borrowing the last free floor for a disk's host", []compute.HostCapacity{onDemand, spot},
			[]PendingContainersRow{diskOn(onDemand)}, []int{1}},
	} {
		ids, hosts, _ := pack(c.hosts, c.pending, nil)
		placed := map[uuid.UUID]uuid.UUID{}
		for i, id := range ids {
			placed[id] = hosts[i]
		}
		for i, want := range c.want {
			got, ok := placed[c.pending[i].ID]
			if want < 0 && ok || want >= 0 && got != uuid.UUID(c.hosts[want].Host) {
				t.Errorf("%s: container %d on %v, want host %d", c.name, i, got, want)
			}
		}
	}
}

func TestConcurrentPlacersNeverOversubscribeHosts(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	s := newScheduling(pool)
	for range 3 {
		dbtest.NewHost(t, pool, 4000, 4*gib)
	}
	releases := []release{newRelease(t, pool), newRelease(t, pool), newRelease(t, pool)}

	for round := range 10 {
		for i := range 30 {
			pendingContainer(t, pool, releases[i%3], int64(500+(i%3)*500), int64(256<<20)*int64(1+i%4), time.Duration(i)*time.Second)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if _, err := s.Place(t.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()

		var over int
		if err := pool.QueryRow(t.Context(), `
select count(*) from (
    select h.id from hosts h join containers c on c.host_id = h.id and c.state <> 'stopped'
    group by h.id
    having sum(c.cpu_millis) > max(h.cpu_millis) or sum(c.memory_bytes) > max(h.memory_bytes)
) over_capacity`).Scan(&over); err != nil {
			t.Fatal(err)
		}
		if over != 0 {
			t.Fatalf("round %d: %d hosts oversubscribed", round, over)
		}
		dbtest.Exec(t, pool, "update containers set state = 'stopped', stopped_at = now()")
	}
}

func TestPlacementSkipsAHostMarkedLostConcurrently(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	s := newScheduling(pool)
	host := dbtest.NewHost(t, pool, 4000, 8*gib)
	container := pendingContainer(t, pool, newRelease(t, pool), 1000, gib, time.Minute)

	dbtest.ServingServer(t, pool)
	loss, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loss.Rollback(t.Context()) }()
	if _, err := loss.Exec(t.Context(), "update hosts set last_seen_at = now() - interval '1 minute' where id = $1", host); err != nil {
		t.Fatal(err)
	}
	if marked, err := compute.MarkLost(t.Context(), loss, compute.HostID(host)); err != nil || !marked {
		t.Fatalf("mark lost: %v, %v", marked, err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := s.Place(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	dbtest.WaitForLockWaitsOr(t, pool, 1, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	if err := loss.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-done
	var state string
	var assigned *uuid.UUID
	if err := pool.QueryRow(t.Context(), "select state, host_id from containers where id = $1", container).Scan(&state, &assigned); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || assigned != nil {
		t.Fatalf("container %s on %v, want pending off the lost host", state, assigned)
	}
}

func TestGPUWorkEvictsIdleCPUWorkFirstThenBusyAndFits(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	s := newScheduling(pool)
	host := dbtest.NewHost(t, pool, 4000, 16*gib)
	dbtest.Exec(t, pool, "update hosts set provider = 'aws', market = 'spot', gpu_type = 'T4', gpu_count = 2 where id = $1", host)
	cpuWork, gpuWork := newRelease(t, pool), newRelease(t, pool)
	dbtest.Exec(t, pool, `update releases set spec = '{"kind": "function", "resources": {"gpu": ["T4"]}}' where id = $1`, gpuWork.id)
	live := func(ago time.Duration) (container, task uuid.UUID) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 2 << 30, now(), now()) returning id`, cpuWork.workspace, cpuWork.id, host).Scan(&container); err != nil {
			t.Fatal(err)
		}
		if ago == 0 {
			return container, uuid.Nil
		}
		var attempt uuid.UUID
		if err := pool.QueryRow(t.Context(), `
with task as (insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, started_at)
              select $1, workload_id, id, 'running', 1, 1, now() from releases where id = $2 returning id)
insert into attempts (task_id, number, container_id, state, started_at, deadline_at)
select task.id, 1, $3, 'running', now() - make_interval(secs => $4), now() + interval '1 hour' from task returning task_id, id`,
			cpuWork.workspace, cpuWork.id, container, ago.Seconds()).Scan(&task, &attempt); err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, pool, "update tasks set current_attempt_id = $1 where id = $2", attempt, task)
		return container, task
	}
	idle, _ := live(0)
	longer, _ := live(10 * time.Minute)
	newest, retried := live(time.Minute)
	first := pendingContainer(t, pool, gpuWork, 2000, 4*gib, 2*time.Minute)
	second := pendingContainer(t, pool, gpuWork, 1000, 2*gib, time.Minute)
	dbtest.Exec(t, pool, "update containers set gpu_count = 1 where id in ($1, $2)", first, second)

	if n := place(t, s); n != 2 {
		t.Fatalf("assigned %d of the two GPU containers", n)
	}
	for id, want := range map[uuid.UUID]string{first: "starting", second: "starting", idle: "stopped", newest: "stopped", longer: "ready"} {
		var state string
		if err := pool.QueryRow(t.Context(), "select state from containers where id = $1", id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != want {
			t.Errorf("container %s is %s, want %s", id, state, want)
		}
	}
	var status string
	var preemptions, maxAttempts int
	var preempted bool
	if err := pool.QueryRow(t.Context(), `
select t.status, t.preemptions, t.max_attempts, a.preempted from tasks t join attempts a on a.task_id = t.id where t.id = $1`,
		retried).Scan(&status, &preemptions, &maxAttempts, &preempted); err != nil {
		t.Fatal(err)
	}
	if status != "queued" || preemptions != 1 || maxAttempts != 2 || !preempted {
		t.Errorf("the evicted task is %s after %d preemptions with %d attempts, its attempt preempted %v; want queued after one, its retry not spent, and preempted, which bills nothing",
			status, preemptions, maxAttempts, preempted)
	}
}

func TestAPoolHostTakesOnlyTheDatabasesPackedOntoItAndADatabaseGoesNowhereElse(t *testing.T) {
	t.Parallel()
	type fixture struct {
		pool           *pgxpool.Pool
		database       uuid.UUID
		bound, general uuid.UUID
	}
	poolHost := func(t *testing.T, pool *pgxpool.Pool, millis, memory int64) uuid.UUID {
		t.Helper()
		host := dbtest.NewHost(t, pool, millis, memory)
		dbtest.Exec(t, pool, `update hosts set kind = 'platform', account_id = null, market = 'on_demand', database_pool = true,
       agent_features = array[$2::text] where id = $1`, host, string(compute.AgentDatabaseIdentity))
		return host
	}
	general := func(t *testing.T, f *fixture) { f.general = dbtest.NewHost(t, f.pool, 64000, 64*gib) }
	own := func(t *testing.T, f *fixture) { f.bound = poolHost(t, f.pool, 2000, 4*gib) }
	another := func(t *testing.T, f *fixture) { poolHost(t, f.pool, 64000, 64*gib) }
	ownOnSpot := func(t *testing.T, f *fixture) {
		own(t, f)
		dbtest.Exec(t, f.pool, "update hosts set market = 'spot' where id = $1", f.bound)
	}
	cases := []struct {
		name          string
		hosts         []func(*testing.T, *fixture)
		engine, other int
		// standby makes the database a standby of another.
		standby bool
		want    func(fixture) []*uuid.UUID
	}{
		{
			name:  "a primary's container waits when the pool host it was packed onto is a Spot host",
			hosts: []func(*testing.T, *fixture){ownOnSpot}, engine: 1,
			want: func(fixture) []*uuid.UUID { return []*uuid.UUID{nil} },
		},
		{
			name:  "a standby's container lands on the Spot pool host it was packed onto",
			hosts: []func(*testing.T, *fixture){ownOnSpot}, engine: 1, standby: true,
			want: func(f fixture) []*uuid.UUID { return []*uuid.UUID{&f.bound} },
		},
		{
			name:  "a database's container lands on the pool host it was packed onto though others have more room",
			hosts: []func(*testing.T, *fixture){general, another, own}, engine: 1,
			want: func(f fixture) []*uuid.UUID { return []*uuid.UUID{&f.bound} },
		},
		{
			name: "a database's container waits when the pool host it was packed onto has no room for it",
			hosts: []func(*testing.T, *fixture){another, func(t *testing.T, f *fixture) {
				f.bound = poolHost(t, f.pool, 900, gib/2)
			}},
			engine: 1,
			want:   func(fixture) []*uuid.UUID { return []*uuid.UUID{nil} },
		},
		{
			name: "a database's container waits while the agent of the pool host it was packed onto predates database uids",
			hosts: []func(*testing.T, *fixture){func(t *testing.T, f *fixture) {
				own(t, f)
				dbtest.Exec(t, f.pool, "update hosts set agent_features = '{}' where id = $1", f.bound)
			}},
			engine: 1,
			want:   func(fixture) []*uuid.UUID { return []*uuid.UUID{nil} },
		},
		{
			name:  "a database's container waits when only other hosts have room",
			hosts: []func(*testing.T, *fixture){general, another}, engine: 1,
			want: func(fixture) []*uuid.UUID { return []*uuid.UUID{nil} },
		},
		{
			name:  "other work waits when only a pool host has room",
			hosts: []func(*testing.T, *fixture){own}, other: 1,
			want: func(fixture) []*uuid.UUID { return []*uuid.UUID{nil} },
		},
		{
			name:  "other work takes a general host though an idle pool host fits it tighter",
			hosts: []func(*testing.T, *fixture){own, general}, other: 1,
			want: func(f fixture) []*uuid.UUID { return []*uuid.UUID{&f.general} },
		},
		{
			name: "a waiting database's container reserves no room on a general host",
			hosts: []func(*testing.T, *fixture){func(t *testing.T, f *fixture) {
				f.general = dbtest.NewHost(t, f.pool, 1000, gib)
			}},
			engine: 1, other: 1,
			want: func(f fixture) []*uuid.UUID { return []*uuid.UUID{nil, &f.general} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := fixture{pool: dbtest.New(t)}
			engine := newRelease(t, f.pool)
			dbtest.Exec(t, f.pool, `update releases set spec = jsonb_set(spec, '{placement}', '{"preemptible": false}') where id = $1`, engine.id)
			workload := dbtest.One[uuid.UUID](t, f.pool, "select workload_id from releases where id = $1", engine.id)
			node := dbtest.Database{Workspace: engine.workspace, Name: "orders", Workload: &workload}
			if tc.standby {
				primary := dbtest.NewDatabase(t, f.pool, dbtest.Database{Workspace: engine.workspace, Name: "orders"}).ID
				node.Name, node.ReplicaOf = "orders_r1", &primary
			}
			f.database = dbtest.NewDatabase(t, f.pool, node).ID
			for _, host := range tc.hosts {
				host(t, &f)
			}
			var containers []uuid.UUID
			for range tc.engine {
				container := pendingContainer(t, f.pool, engine, 1000, gib, time.Hour)
				if f.bound != uuid.Nil {
					dbtest.Exec(t, f.pool, "update containers set capacity_host_id = $2 where id = $1", container, f.bound)
				}
				containers = append(containers, container)
			}
			for range tc.other {
				containers = append(containers, pendingContainer(t, f.pool, newRelease(t, f.pool), 1000, gib, time.Minute))
			}

			place(t, newScheduling(f.pool))
			for n, want := range tc.want(f) {
				got := dbtest.One[*uuid.UUID](t, f.pool, "select host_id from containers where id = $1", containers[n])
				if (got == nil) != (want == nil) || got != nil && *got != *want {
					t.Errorf("container %d is on host %v, want %v", n, got, want)
				}
			}
		})
	}
}
