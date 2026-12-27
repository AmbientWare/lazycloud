package execution

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

const databaseSpec = `{"name": "orders", "keep_warm_seconds": -1, "pod": {"kind": "database", "command": ["start"]}}`

type databaseFixture struct {
	releaseFixture
	volume uuid.UUID
}

func deployedDatabase(t *testing.T, pool *pgxpool.Pool, durable bool) databaseFixture {
	t.Helper()
	f := databaseFixture{releaseFixture: deployedWorkload(t, pool, "db", "pod", "orders", databaseSpec)}
	dbtest.Exec(t, pool, "update apps set system = true where id = $1", f.app)
	d := dbtest.Database{Workspace: uuid.UUID(f.workspace), Name: "orders", Workload: &f.workload}
	if durable {
		d.Volume = &dbtest.BlockVolume{Region: "us-east-1", Zone: "us-east-1a", SizeGiB: 10}
	}
	f.volume = dbtest.NewDatabase(t, pool, d).Volume
	return f
}

func (f databaseFixture) container(t *testing.T, pool *pgxpool.Pool, state ContainerState, host *uuid.UUID, age time.Duration) uuid.UUID {
	t.Helper()
	return dbtest.One[uuid.UUID](t, pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, created_at, assigned_at)
values ($1, $2, $3, $4, $5, 1, 1000, 1 << 29, now() - make_interval(secs => $6),
        case when $5::uuid is not null then now() - make_interval(secs => $6) end)
returning id`, uuid.UUID(f.workspace), f.release, f.workload, string(state), host, age.Seconds())
}

func (f databaseFixture) ready(t *testing.T, e *Execution) (uuid.UUID, ContainerID) {
	t.Helper()
	if created := planPods(t, e).Created; created != 1 {
		t.Fatalf("planning started %d containers for a new database, want 1", created)
	}
	host := newHost(t, e.pool)
	container := startOnHost(t, e, f.releaseFixture, host)[0]
	report(t, e, host, container, ReportReady)
	return host, container
}

func report(t *testing.T, e *Execution, host uuid.UUID, container ContainerID, phase ReportPhase) {
	t.Helper()
	if _, err := e.ApplyReport(t.Context(), compute.HostID(host), ContainerReport{Container: container, Phase: phase}); err != nil {
		t.Fatal(err)
	}
}

func hold(t *testing.T, e *Execution, f databaseFixture) StartHoldKind {
	t.Helper()
	holds, err := e.DatabaseStartHolds(t.Context(), []uuid.UUID{f.workload})
	if err != nil {
		t.Fatal(err)
	}
	return holds[f.workload].Kind
}

func timeOutStarts(t *testing.T, e *Execution) {
	t.Helper()
	if err := e.TimeOutStarts(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
}

func TestAPendingDatabaseContainerOutlivesTheQueueTimeout(t *testing.T) {
	t.Parallel()
	for _, wait := range []compute.CapacityWait{
		compute.WaitProvisioning, compute.WaitCooldown, compute.WaitQuota, compute.WaitLimit, compute.WaitNoOffer,
	} {
		t.Run(string(wait), func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			e := NewExecution(pool)
			f := deployedDatabase(t, pool, true)
			requested := newHost(t, pool)
			dbtest.Exec(t, pool, "update hosts set provider = 'aws', phase = 'requested' where id = $1", requested)
			id := f.container(t, pool, ContainerPending, nil, compute.DefaultPolicy().QueueTimeout+time.Minute)
			dbtest.Exec(t, pool, "update containers set capacity_wait = $2, capacity_host_id = $3 where id = $1", id, string(wait), requested)

			timeOutStarts(t, e)
			if state := containerState(t, pool, id); state != ContainerPending {
				t.Fatalf("the database container past the queue timeout is %s, want pending", state)
			}
			holds, err := e.DatabaseStartHolds(t.Context(), []uuid.UUID{f.workload})
			if h := holds[f.workload]; err != nil || h.Kind != HoldHostWait || h.Capacity != wait {
				t.Fatalf("the database's start hold is %+v, %v; want a host wait on %s", h, err, wait)
			}
		})
	}
}

func TestADatabaseVolumeWaitIsOutsideTheStartDeadline(t *testing.T) {
	t.Parallel()
	past := StartTimeout + time.Minute
	cases := []struct {
		name      string
		reports   []ReportPhase
		waitEnded time.Duration
		volume    string
		hold      StartHoldKind
		want      ContainerState
		message   string
	}{
		{name: "it never asked for its volume", reports: []ReportPhase{ReportPreparing}, want: ContainerStopped},
		{name: "it waits for a volume another holds", reports: []ReportPhase{ReportWaitingForVolume}, hold: HoldVolumeWait, want: ContainerStarting},
		{
			name: "its wait ended within the timeout", reports: []ReportPhase{ReportWaitingForVolume, ReportPreparing},
			waitEnded: StartTimeout - time.Minute, want: ContainerStarting,
		},
		{
			name: "its wait ended longer ago than the timeout", reports: []ReportPhase{ReportWaitingForVolume, ReportPreparing},
			waitEnded: past, want: ContainerStopped,
		},
		{
			name: "it waits for a lost volume", reports: []ReportPhase{ReportWaitingForVolume},
			volume: "state = 'lost'", hold: HoldVolumeUnavailable, want: ContainerStopped, message: "lost",
		},
		{
			name: "it waits for a volume being deleted", reports: []ReportPhase{ReportWaitingForVolume},
			volume: "delete_requested_at = now()", hold: HoldVolumeUnavailable, want: ContainerStopped, message: "deleting",
		},
		{
			name: "it waits for a volume that carries a failure", reports: []ReportPhase{ReportWaitingForVolume},
			volume: "failure_code = 'still_attached', failure_message = 'EC2 shows the volume in use', failed_at = now()",
			hold:   HoldVolumeUnavailable, want: ContainerStopped, message: "still_attached: EC2 shows the volume in use",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			e := NewExecution(pool)
			f := deployedDatabase(t, pool, true)
			host := newHost(t, pool)
			starting := f.container(t, pool, ContainerStarting, &host, past)
			for _, phase := range tc.reports {
				report(t, e, host, ContainerID(starting), phase)
			}
			dbtest.Exec(t, pool, "update containers set volume_wait_at = now() - make_interval(secs => $2) where id = $1 and volume_wait_at is not null",
				starting, past.Seconds())
			dbtest.Exec(t, pool, "update containers set volume_ready_at = now() - make_interval(secs => $2) where id = $1 and volume_ready_at is not null",
				starting, tc.waitEnded.Seconds())
			if tc.volume != "" {
				dbtest.Exec(t, pool, "update block_volumes set "+tc.volume+" where id = $1", f.volume)
			}

			if got := hold(t, e, f); got != tc.hold {
				t.Fatalf("the database's start is held by %q, want %q", got, tc.hold)
			}
			timeOutStarts(t, e)
			state := containerState(t, pool, starting)
			message := dbtest.One[string](t, pool, "select coalesce(exit_message, '') from containers where id = $1", starting)
			if state != tc.want || !strings.Contains(message, tc.message) {
				t.Fatalf("the container past the start timeout is %s (%q), want %s naming %q", state, message, tc.want, tc.message)
			}
		})
	}
}

func TestADatabaseStartsAgainWhateverEndedItsContainer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		end  func(*testing.T, *Execution, uuid.UUID, ContainerID)
	}{
		{
			name: "its host is lost",
			end: func(t *testing.T, e *Execution, host uuid.UUID, _ ContainerID) {
				dbtest.Exec(t, e.pool, `update hosts set market = 'on_demand', database_pool = true,
last_seen_at = now() - make_interval(secs => $2) where id = $1`, host, (compute.DatabaseLivenessTimeout + time.Minute).Seconds())
				dbtest.ServingServer(t, e.pool)
				if err := e.ReleaseLostHosts(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "its host comes back from a reboot without it",
			end: func(t *testing.T, e *Execution, host uuid.UUID, _ ContainerID) {
				if _, err := e.ReconcileHost(t.Context(), compute.HostID(host), nil); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			e := NewExecution(pool)
			f := deployedDatabase(t, pool, false)
			host, container := f.ready(t, e)

			tc.end(t, e, host, container)
			if state := containerState(t, pool, uuid.UUID(container)); state != ContainerStopped {
				t.Fatalf("the container is %s, want stopped", state)
			}
			dbtest.Exec(t, pool, "update containers set stopped_at = stopped_at - make_interval(secs => $1)", startBackoffMax.Seconds())
			if created := planPods(t, e).Created; created != 1 {
				t.Fatalf("planning started %d containers after the stop, want 1", created)
			}
		})
	}
}

func TestADatabaseThatCannotStartStopsStartingUntilItIsStartedAgain(t *testing.T) {
	t.Parallel()
	crash := func(t *testing.T, e *Execution, _ databaseFixture, host uuid.UUID, container ContainerID) {
		exited(t, e, host, container, ContainerExit{Reason: StopCrashed, Message: "exit code 1"})
	}
	unrunnable := func(t *testing.T, e *Execution, _ databaseFixture, host uuid.UUID, container ContainerID) {
		exited(t, e, host, container, ContainerExit{Reason: StopLoadError, Message: "start \"postgres\": not found"})
	}
	sicken := func(served time.Duration) func(*testing.T, *Execution, databaseFixture, uuid.UUID, ContainerID) {
		return func(t *testing.T, e *Execution, _ databaseFixture, host uuid.UUID, container ContainerID) {
			report(t, e, host, container, ReportReady)
			dbtest.Exec(t, e.pool, "update containers set ready_at = now() - make_interval(secs => $2) where id = $1", uuid.UUID(container), served.Seconds())
			report(t, e, host, container, ReportUnhealthy)
			exited(t, e, host, container, ContainerExit{Reason: StopRequested})
		}
	}
	waitFor := func(volume string) func(*testing.T, *Execution, databaseFixture, uuid.UUID, ContainerID) {
		return func(t *testing.T, e *Execution, f databaseFixture, host uuid.UUID, container ContainerID) {
			dbtest.Exec(t, e.pool, "update block_volumes set "+volume+" where id = $1", f.volume)
			report(t, e, host, container, ReportWaitingForVolume)
			dbtest.Exec(t, e.pool, "update containers set assigned_at = now() - make_interval(secs => $2) where id = $1",
				uuid.UUID(container), (StartTimeout + time.Minute).Seconds())
			timeOutStarts(t, e)
		}
	}
	const failure = "failure_code = 'zone_mismatch', failure_message = 'the volume is elsewhere', failed_at = now()"
	for _, tc := range []struct {
		name   string
		fail   func(*testing.T, *Execution, databaseFixture, uuid.UUID, ContainerID)
		starts int
	}{
		{name: "its engine exits before it is ready", fail: crash, starts: StartFailureLimit},
		{name: "its engine cannot be run", fail: unrunnable, starts: StartFailureLimit},
		{name: "its engine turns unhealthy soon after each start", fail: sicken(time.Second), starts: StartFailureLimit},
		{name: "its engine turns unhealthy after serving a long time", fail: sicken(databaseSteadyAfter + time.Minute)},
		{name: "its volume is lost", fail: waitFor("state = 'lost'"), starts: 1},
		{name: "its volume carries a failure storage cannot retry past", fail: waitFor(failure), starts: 1},
		{name: "its volume waits on something storage still checks", fail: waitFor(failure + ", blocked_at = now()"), starts: StartFailureLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			e := NewExecution(pool)
			f := deployedDatabase(t, pool, true)
			host := newHost(t, pool)
			restarted := func() int {
				dbtest.Exec(t, pool, "update containers set stopped_at = stopped_at - make_interval(secs => $1)", startBackoffMax.Seconds())
				return planPods(t, e).Created
			}
			planPods(t, e)
			for n := 1; n <= max(tc.starts, StartFailureLimit+1); n++ {
				container := startOnHost(t, e, f.releaseFixture, host)[0]
				tc.fail(t, e, f, host, container)
				if state := containerState(t, pool, uuid.UUID(container)); state != ContainerStopped {
					t.Fatalf("after failed start %d the container is %s, want stopped", n, state)
				}
				dbtest.Exec(t, pool, "update block_volumes set state = 'available', failure_code = null, failure_message = null, failed_at = null, blocked_at = null where id = $1", f.volume)
				want := 1
				if n == tc.starts {
					want = 0
				}
				if created := restarted(); created != want {
					t.Fatalf("after failed start %d planning started %d containers, want %d", n, created, want)
				}
				if want == 0 {
					break
				}
			}
			if tc.starts == 0 {
				return
			}
			if held, err := e.RetryStart(t.Context(), f.release); err != nil || held != nil {
				t.Fatalf("starting it again = %+v, %v; want it to go ahead", held, err)
			}
			if created := planPods(t, e).Created; created != 1 {
				t.Fatalf("started again, planning started %d containers, want 1", created)
			}
		})
	}
}

func TestADatabaseWithNoContainerAtItsAccountsContainerLimitNamesTheLimit(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedDatabase(t, pool, false)
	unwaive(t, pool, f.releaseFixture, billing.NanosPerUSD)
	if got := hold(t, e, f); got != "" {
		t.Fatalf("under the limit the database's start is held by %q", got)
	}
	busyAccount(t, pool, f.workspace, noCardContainerLimit(t, pool))
	if created := planPods(t, e).Created; created != 0 {
		t.Fatalf("planning started %d containers at the account's limit", created)
	}
	holds, err := e.DatabaseStartHolds(t.Context(), []uuid.UUID{f.workload})
	if h := holds[f.workload]; err != nil || h.Kind != HoldContainerLimit || h.Message == "" {
		t.Fatalf("the database's start hold is %+v, %v; want the container limit with its reason", h, err)
	}
}

func TestADatabaseContainerBillsAsItsNodesRole(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	primary := deployedDatabase(t, pool, false)
	root := dbtest.One[uuid.UUID](t, pool, "select id from databases where workload_id = $1", primary.workload)
	standby := dbtest.NewDatabase(t, pool, dbtest.Database{
		Workspace: uuid.UUID(primary.workspace), Name: "orders_r1", ReplicaOf: &root,
		Spec: apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindPod, Name: "orders_r1", KeepWarmSeconds: new(-1),
			Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
			Pod:       &apitypes.PodSpec{Kind: apitypes.PodKindDatabase, Database: &apitypes.PodDatabase{Engine: apitypes.Postgres}},
		},
	})
	class := func(release uuid.UUID) billing.RateClass {
		t.Helper()
		return billing.RateClass(dbtest.One[string](t, pool, "select rate_class from containers where release_id = $1 and state <> 'stopped'", release))
	}

	planPods(t, e)
	if p, s := class(primary.release), class(standby.Release); p != billing.DatabaseClass(false) || s != billing.DatabaseClass(true) {
		t.Fatalf("the primary's container bills as %s and the standby's as %s, want %s and %s",
			p, s, billing.DatabaseClass(false), billing.DatabaseClass(true))
	}

	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		return errors.Join(BillDatabaseNode(t.Context(), tx, standby.Workload, false), BillDatabaseNode(t.Context(), tx, primary.workload, true))
	})
	if err != nil {
		t.Fatal(err)
	}
	if p, s := class(primary.release), class(standby.Release); p != billing.DatabaseClass(true) || s != billing.DatabaseClass(false) {
		t.Fatalf("after the nodes exchanged roles the old primary's container bills as %s and the new one's as %s, want %s and %s",
			p, s, billing.DatabaseClass(true), billing.DatabaseClass(false))
	}

	dbtest.Exec(t, pool, "update containers set state = 'stopped', stopped_at = now(), stop_reason = 'stopped' where release_id = $1", primary.release)
	promotion, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = promotion.Rollback(context.WithoutCancel(t.Context())) })
	if _, err := promotion.Exec(t.Context(), "select 1 from databases where id = $1 for update", root); err != nil {
		t.Fatal(err)
	}
	if _, err := promotion.Exec(t.Context(), "update databases set primary_id = $2 where id = $1", root, standby.ID); err != nil {
		t.Fatal(err)
	}
	planned := make(chan error, 1)
	go func() {
		_, err := e.PlanPods(t.Context(), slog.New(slog.DiscardHandler))
		planned <- err
	}()
	dbtest.WaitForLockWaitsOr(t, pool, 1, func() bool { return len(planned) > 0 })
	if err := promotion.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-planned; err != nil {
		t.Fatal(err)
	}
	if p := class(primary.release); p != billing.DatabaseClass(true) {
		t.Fatalf("the old primary's container planned beside the promotion bills as %s, want %s", p, billing.DatabaseClass(true))
	}
}

func TestAnUnhealthyDatabaseContainerDrainsThenRestartsAfterBackoff(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedDatabase(t, pool, false)
	host, container := f.ready(t, e)
	pod := deployedPod(t, pool, "pod", 600)
	podHost, podContainer := placedContainer(t, pool, pod, ContainerReady, 1)

	for range 2 {
		report(t, e, host, container, ReportUnhealthy)
		report(t, e, uuid.UUID(podHost), podContainer, ReportUnhealthy)
	}
	if state := containerState(t, pool, uuid.UUID(podContainer)); state != ContainerReady {
		t.Fatalf("a pod with no probe limit reported unhealthy is %s, want ready", state)
	}
	if state := containerState(t, pool, uuid.UUID(container)); state != ContainerDraining {
		t.Fatalf("the unhealthy database container is %s, want draining", state)
	}
	if failures := dbtest.One[int32](t, pool, "select start_failures from releases where id = $1", f.release); failures != 1 {
		t.Fatalf("two unhealthy reports counted %d failed starts, want 1", failures)
	}
	commands, err := e.HostCommands(t.Context(), compute.HostID(host))
	if err != nil || len(commands.Stop) != 1 || commands.Stop[0].Container != container || commands.Stop[0].Grace != DatabaseStopGrace {
		t.Fatalf("host commands %+v, %v; want one stop of the container with the database stop grace", commands.Stop, err)
	}
	if created := planPods(t, e).Created; created != 0 {
		t.Fatalf("planning started %d containers while the unhealthy one drains", created)
	}

	exited(t, e, host, container, ContainerExit{Reason: StopRequested})
	if result := planPods(t, e); result.Created != 0 || result.RetryAt.IsZero() {
		t.Fatalf("right after the unhealthy container stopped planning returned %+v, want a held start with a retry time", result)
	}
	dbtest.Exec(t, pool, "update containers set stopped_at = stopped_at - make_interval(secs => $1)", startBackoffMax.Seconds())
	if created := planPods(t, e).Created; created != 1 {
		t.Fatalf("planning started %d containers after the backoff, want 1", created)
	}
}

func TestADatabaseRedeployStopsTheOldContainerBeforeStartingTheNew(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedDatabase(t, pool, false)
	host, old := f.ready(t, e)
	next := newVersion(t, pool, f.releaseFixture, databaseSpec)
	dbtest.Exec(t, pool, "update workloads set active_release_id = $1 where id = $2", next.release, f.workload)

	planPods(t, e)
	if state := containerState(t, pool, uuid.UUID(old)); state != ContainerDraining {
		t.Fatalf("the replaced release's container is %s, want draining before the new release is ready", state)
	}
	steps := []struct {
		name     string
		draining time.Duration
		hold     StartHoldKind
	}{
		{name: "within its stop grace", draining: DatabaseStopGrace},
		{name: "past its stop grace and margin", draining: DatabaseStopGrace + databaseDrainMargin + time.Second, hold: HoldOldContainer},
	}
	for _, step := range steps {
		dbtest.Exec(t, pool, "update containers set drain_started_at = now() - make_interval(secs => $2) where id = $1", uuid.UUID(old), step.draining.Seconds())
		planPods(t, e)
		if states := containerStates(t, pool, next.release); len(states) != 0 {
			t.Fatalf("%s: the new release has containers %v while the old one still runs", step.name, states)
		}
		if got := hold(t, e, f); got != step.hold {
			t.Fatalf("%s: the database's start is held by %q, want %q", step.name, got, step.hold)
		}
	}

	exited(t, e, host, old, ContainerExit{Reason: StopRequested})
	planPods(t, e)
	if states := containerStates(t, pool, next.release); states[ContainerPending] != 1 || len(states) != 1 {
		t.Fatalf("the new release has containers %v once the old one stopped, want one pending", states)
	}
	if got := hold(t, e, f); got != HoldHostWait {
		t.Fatalf("the database's start is held by %q after the old container stopped, want its wait for a host", got)
	}
}

func TestADatabaseContainerStartsWithItsReservedMemoryAsAHardLimitAndItsHostsType(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedDatabase(t, pool, false)
	planPods(t, e)
	reserved := dbtest.One[int64](t, pool, "select memory_bytes from containers where release_id = $1", f.release)
	host := dbtest.NewHost(t, pool, 2000, reserved-1<<20)
	hostType := compute.Catalog(true)[0].Name
	dbtest.Exec(t, pool, "update hosts set instance_type = $2 where id = $1", host, hostType)
	dbtest.Exec(t, pool, "update containers set state = 'starting', host_id = $2, assigned_at = now() where release_id = $1", f.release, host)
	commands, err := e.HostCommands(t.Context(), compute.HostID(host))
	if err != nil || len(commands.Start) != 1 {
		t.Fatalf("start commands %+v, %v; want one", commands.Start, err)
	}
	start := commands.Start[0]
	if start.MemoryBytes != reserved || start.MemoryLimitBytes != reserved || start.Database == nil || start.Database.HostType != hostType {
		t.Errorf("the start reserves %d bytes with a limit of %d on %+v, want both %d on %s",
			start.MemoryBytes, start.MemoryLimitBytes, start.Database, reserved, hostType)
	}
}

func TestADatabaseRunsAtMostOneContainer(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedDatabase(t, pool, false)
	dbtest.Exec(t, pool, `update releases set spec = spec || '{"autoscaler": {"max_containers": 3}}' where id = $1`, f.release)
	dbtest.Exec(t, pool, "insert into pod_states (workload_id, replicas) values ($1, 3)", f.workload)

	planPods(t, e)
	if states := containerStates(t, pool, f.release); states[ContainerPending] != 1 || len(states) != 1 {
		t.Fatalf("a database scaled to 3 has containers %v, want one pending", states)
	}
}

func TestASystemAppsContainerHasNoWorkspaceAuthority(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := NewExecution(pool)
	f := deployedPod(t, pool, "pod", 600)
	host, container := placedContainer(t, pool, f, ContainerReady, 1)
	peer := podBeside(t, pool, f.workspace, "api")
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return PodsChanged(ctx, tx, f.workspace) }); err != nil {
		t.Fatal(err)
	}
	address := podAddress(dbtest.One[int32](t, pool, "select index from pod_addresses where workload_id = $1", peer.workload))

	if _, err := e.ContainerPrincipal(ctx, host, container, nil); err != nil {
		t.Fatalf("a user app's container is refused as its workspace: %v", err)
	}
	if _, err := e.PodConnection(ctx, host, container, address); err != nil {
		t.Fatalf("a user app's container is refused a pod connection: %v", err)
	}
	if networks, _, err := e.InternalNetworks(ctx, host); err != nil || len(networks) != 1 {
		t.Fatalf("a user app's container is named %d networks, %v; want 1", len(networks), err)
	}

	dbtest.Exec(t, pool, "update apps set system = true where id = $1", f.app)
	if _, err := e.ContainerPrincipal(ctx, host, container, nil); !errors.Is(err, ErrNotAssigned) {
		t.Fatalf("a system app's container as its workspace = %v, want ErrNotAssigned", err)
	}
	if _, err := e.PodConnection(ctx, host, container, address); !errors.Is(err, ErrNetworkLimited) {
		t.Fatalf("a system app's container opening a pod connection = %v, want ErrNetworkLimited", err)
	}
	if networks, _, err := e.InternalNetworks(ctx, host); err != nil || len(networks) != 0 {
		t.Fatalf("a system app's container is named %d networks, %v; want none", len(networks), err)
	}
}

func TestAWorkspacesContainerReachesItsDatabaseByName(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	e := NewExecution(pool)
	db := deployedDatabase(t, pool, false)
	host := newHost(t, pool)
	container := dbtest.One[uuid.UUID](t, pool, `
with app as (insert into apps (workspace_id, name, state) values ($1, 'reports', 'active') returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'summarize', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{"resources": {"cpu_millis": 1000, "memory_mib": 512}}', sha256('user spec'), sha256('user src') from wl
             returning id, workload_id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select $1, rel.id, rel.workload_id, 'ready', $2, 1, 1000, 1 << 28, now() from rel returning id`, uuid.UUID(db.workspace), host)
	address := aliasAddress(t, pool, db.workspace, "orders")

	networks, _, err := e.InternalNetworks(ctx, compute.HostID(host))
	if err != nil || len(networks) != 1 || len(networks[0].Pods) != 1 || networks[0].Pods[0] != (InternalPod{Name: "orders.db.internal", Address: address}) {
		t.Fatalf("the networks of a user container's host = %+v, %v; want the database named orders.db.internal at %s", networks, err, address)
	}
	route, err := e.PodConnection(ctx, compute.HostID(host), ContainerID(container), address)
	if err != nil || route.Workload != db.workload {
		t.Fatalf("a user container's connection to its workspace's database = %+v, %v; want the database's workload", route, err)
	}

	for _, limit := range []struct{ name, set string }{
		{"an egress allow list", "allow_list = '{example.com}'"},
		{"a blocked network", "allow_list = '{}', block_network = true"},
	} {
		dbtest.Exec(t, pool, "update containers set "+limit.set+" where id = $1", container)
		if _, err := e.PodConnection(ctx, compute.HostID(host), ContainerID(container), address); !errors.Is(err, ErrNetworkLimited) {
			t.Errorf("a container with %s connecting to its workspace's database = %v, want ErrNetworkLimited", limit.name, err)
		}
		if networks, _, err := e.InternalNetworks(ctx, compute.HostID(host)); err != nil || len(networks) != 0 {
			t.Errorf("a container with %s is named %d networks, %v; want none", limit.name, len(networks), err)
		}
	}

	stranger := deployedPod(t, pool, "pod", 600)
	strangerHost, strangerContainer := placedContainer(t, pool, stranger, ContainerReady, 1)
	if _, err := e.PodConnection(ctx, strangerHost, strangerContainer, address); !errors.Is(err, ErrNotFound) {
		t.Errorf("another workspace's container connecting to the database's address = %v, want ErrNotFound", err)
	}
	networks, _, err = e.InternalNetworks(ctx, strangerHost)
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		for _, pod := range network.Pods {
			if network.Workspace == db.workspace || pod.Name == "orders.db.internal" {
				t.Errorf("another workspace's container is named %+v of workspace %s, want nothing of the database's workspace", pod, uuid.UUID(network.Workspace))
			}
		}
	}
}
