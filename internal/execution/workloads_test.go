package execution

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const podSpec = `{"name": "web", "source": {"sha256": "00"}, "image": {"python_version": "3.12"},
 "resources": {"cpu_millis": 500, "memory_mib": 256}, "keep_warm_seconds": %d,
 "pod": {"kind": %q, "command": ["python", "-m", "http.server", "8080"], "ports": {"http": 8080}}}`

func deployedPod(t *testing.T, pool *pgxpool.Pool, kind string, keepWarm int) releaseFixture {
	t.Helper()
	workloadKind := "pod"
	if kind == "sandbox" {
		workloadKind = "sandbox"
	}
	return deployedWorkload(t, pool, "tools", workloadKind, "web", fmt.Sprintf(podSpec, keepWarm, kind))
}

func readyOnHost(t *testing.T, pool *pgxpool.Pool, e *Execution, container ContainerID) uuid.UUID {
	t.Helper()
	host := newHost(t, pool)
	if _, err := pool.Exec(t.Context(), "update containers set state = 'starting', host_id = $2, assigned_at = now() where id = $1", uuid.UUID(container), host); err != nil {
		t.Fatal(err)
	}
	if err := e.queries.MarkContainerReady(t.Context(), uuid.UUID(container)); err != nil {
		t.Fatal(err)
	}
	return host
}

func age(t *testing.T, pool *pgxpool.Pool, container ContainerID, by time.Duration) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "update containers set active_until = active_until - make_interval(secs => $2) where id = $1",
		uuid.UUID(container), by.Seconds()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), "update container_leases set expires_at = expires_at - make_interval(secs => $2) where container_id = $1",
		uuid.UUID(container), by.Seconds()); err != nil {
		t.Fatal(err)
	}
}

func TestInstancesStopOnceIdleAndConnectionsKeepThemUp(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "sandbox", 600)
	logger := slog.New(slog.DiscardHandler)

	inst, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release, Timeout: new(60)})
	if err != nil {
		t.Fatalf("create instance: %v", err)
	}
	if inst.Purpose != PurposeInstance || inst.State != ContainerPending || len(inst.Ports) != 1 || inst.Ports[0] != 8080 {
		t.Fatalf("instance = %+v", inst)
	}
	readyOnHost(t, pool, e, inst.ID)
	view, err := e.GetContainer(t.Context(), f.workspace, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	var expires time.Time
	var withinTimeout bool
	if err := pool.QueryRow(t.Context(), "select active_until, active_until > now() and active_until <= now() + interval '60 seconds' from containers where id = $1",
		uuid.UUID(inst.ID)).Scan(&expires, &withinTimeout); err != nil {
		t.Fatal(err)
	}
	if view.ExpiresAt == nil || !view.ExpiresAt.Equal(expires) || !withinTimeout {
		t.Fatalf("instance with a 60s timeout expires at %v, active until %v", view.ExpiresAt, expires)
	}
	if _, err := e.PlanPods(t.Context(), logger); err != nil {
		t.Fatal(err)
	}
	if got := containerState(t, pool, uuid.UUID(inst.ID)); got != ContainerReady {
		t.Fatalf("after planning the instance is %s", got)
	}

	holder := uuid.New()
	if err := e.HoldContainers(t.Context(), holder, []ContainerID{inst.ID}); err != nil {
		t.Fatal(err)
	}
	age(t, pool, inst.ID, 61*time.Second)
	if err := e.HoldContainers(t.Context(), holder, []ContainerID{inst.ID}); err != nil {
		t.Fatal(err)
	}
	stopIdle := func(id ContainerID, want ContainerState, why string) {
		t.Helper()
		if err := e.StopIdle(t.Context(), logger); err != nil {
			t.Fatal(err)
		}
		if got := containerState(t, pool, uuid.UUID(id)); got != want {
			t.Fatalf("%s: the instance is %s, want %s", why, got, want)
		}
	}
	stopIdle(inst.ID, ContainerReady, "stop idle with a connection")
	if err := e.ReleaseContainers(t.Context(), holder, []ContainerID{inst.ID}); err != nil {
		t.Fatal(err)
	}
	stopIdle(inst.ID, ContainerReady, "stop idle inside the window after the connection")
	age(t, pool, inst.ID, 61*time.Second)
	stopIdle(inst.ID, ContainerDraining, "stop idle")

	other, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release})
	if err != nil {
		t.Fatal(err)
	}
	readyOnHost(t, pool, e, other.ID)
	ttl, err := e.SetTTL(t.Context(), CallerUser, f.workspace, other.ID, -1)
	if err != nil || ttl.Seconds != -1 || ttl.ExpiresAt != nil {
		t.Fatalf("ttl = %+v, %v", ttl, err)
	}
	stopIdle(other.ID, ContainerReady, "stop idle without a limit")
	if _, err := e.SetTTL(t.Context(), CallerUser, f.workspace, other.ID, 0); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("a ttl of 0 = %v, want an invalid request", err)
	}
	if _, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release, Timeout: new(0)}); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("an instance that idles for 0 seconds = %v, want an invalid request", err)
	}
	if _, err := e.SetTTL(t.Context(), CallerUser, f.workspace, other.ID, 120); err != nil {
		t.Fatal(err)
	}
	age(t, pool, other.ID, 100*time.Second)
	if err := e.Touch(t.Context(), other.ID); err != nil {
		t.Fatal(err)
	}
	age(t, pool, other.ID, 30*time.Second)
	stopIdle(other.ID, ContainerReady, "a call did not count as activity")
}

func TestInstancesNeedAPodOrAShell(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	fn := deployedFunction(t, pool, `{"name": "summarize", "runtime": "python", "handler": "reports:summarize", "source": {"sha256": "00"},
 "image": {"python_version": "3.12"}, "resources": {"cpu_millis": 250, "memory_mib": 128}, "max_pending_tasks": 100}`)
	if _, err := e.CreateInstance(t.Context(), fn.workspace, InstanceRequest{Release: &fn.release}); err == nil {
		t.Fatal("a function instance was created")
	}
	shell, err := e.CreateInstance(t.Context(), fn.workspace, InstanceRequest{Release: &fn.release, Shell: true})
	if err != nil {
		t.Fatalf("shell container: %v", err)
	}
	if shell.Purpose != PurposeShell || shell.KeepWarm == nil || *shell.KeepWarm != int(shellKeepWarm.Seconds()) {
		t.Fatalf("shell = %+v", shell)
	}
	readyOnHost(t, pool, e, shell.ID)
	submit(t, e, fn, 1)
	host := uuid.Nil
	if err := pool.QueryRow(t.Context(), "select host_id from containers where id = $1", uuid.UUID(shell.ID)).Scan(&host); err != nil {
		t.Fatal(err)
	}
	claimed, err := e.ClaimTasks(t.Context(), listen(t, pool), compute.HostID(host), shell.ID, 1, 0)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("a shell container claimed %d tasks", len(claimed))
	}
}

func TestWorkForAPausedAppIsRefusedNamingTheCommandThatResumesIt(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	fn := deployedFunction(t, pool, `{"max_pending_tasks": 10}`)
	pod := deployedPod(t, pool, "pod", 300)
	dbtest.Exec(t, pool, "update apps set state = 'paused'")
	_, submit := e.Submit(t.Context(), SubmitRequest{Workspace: fn.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(1)})
	_, tunnel := e.PodForSSH(t.Context(), pod.workspace, "tools", "web")
	_, wake := e.WakePod(t.Context(), pod.workspace, pod.workload)
	_, instance := e.CreateInstance(t.Context(), pod.workspace, InstanceRequest{Release: &pod.release})
	for what, refused := range map[string]struct {
		app string
		err error
	}{
		"a submit":      {"reports", submit},
		"an SSH tunnel": {"tools", tunnel},
		"a wake":        {"tools", wake},
		"a scale":       {"tools", e.ScalePod(t.Context(), pod.workspace, pod.workload, 1)},
		"an instance":   {"tools", instance},
	} {
		want := "lazycloud app resume " + refused.app
		if refused.err == nil || apitypes.CodeOf(refused.err) != apitypes.Conflict || !strings.Contains(refused.err.Error(), want) {
			t.Errorf("%s for a paused app: %v; want a conflict naming %q", what, refused.err, want)
		}
	}
}

func TestAContainerHeldByItsPodsScaleShowsNoExpiry(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	logger := slog.New(slog.DiscardHandler)
	f := deployedPod(t, pool, "pod", 300)
	if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PlanPods(t.Context(), logger); err != nil {
		t.Fatal(err)
	}
	container := ContainerID(dbtest.One[uuid.UUID](t, pool, "select id from containers where workload_id = $1", f.workload))
	readyOnHost(t, pool, e, container)
	expiries := func() (listed, instance, pod *time.Time) {
		t.Helper()
		c, err := e.GetContainer(t.Context(), f.workspace, container)
		if err != nil || c.State != ContainerReady {
			t.Fatalf("container %+v, %v; want it ready", c, err)
		}
		i, err := e.Instance(t.Context(), f.workspace, container)
		if err != nil {
			t.Fatal(err)
		}
		view, err := e.PodView(t.Context(), f.workspace, f.workload, func(apitypes.WorkloadSpec) (bool, error) { return false, nil })
		if err != nil {
			t.Fatal(err)
		}
		return c.ExpiresAt, i.ExpiresAt, view.IdleDeadline
	}
	if c, i, pod := expiries(); c == nil || i == nil || pod == nil || !c.Equal(*i) || !c.Equal(*pod) {
		t.Fatalf("container, instance and pod show %v, %v and %v; want the same idle deadline", c, i, pod)
	}

	if err := e.ScalePod(t.Context(), f.workspace, f.workload, 1); err != nil {
		t.Fatal(err)
	}
	age(t, pool, container, 390*time.Second)
	if _, err := e.PlanPods(t.Context(), logger); err != nil {
		t.Fatal(err)
	}
	if c, i, pod := expiries(); c != nil || i != nil || pod != nil {
		t.Fatalf("a container its pod's scale holds past its timeout expires at %v, %v and %v; want no expiry", c, i, pod)
	}
}

func TestPodsFollowConnectionsScalesAndParks(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	logger := slog.New(slog.DiscardHandler)
	f := deployedPod(t, pool, "pod", 300)
	serve := func() []ContainerID {
		t.Helper()
		rows, err := pool.Query(t.Context(), `select c.id from containers c join releases r on r.id = c.release_id
where r.workload_id = $1 and c.purpose = 'serve' and c.state in ('pending', 'starting', 'ready') order by c.id`, f.workload)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []ContainerID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, ContainerID(id))
		}
		return out
	}
	plan := func() {
		t.Helper()
		if _, err := e.PlanPods(t.Context(), logger); err != nil {
			t.Fatal(err)
		}
	}

	plan()
	if n := len(serve()); n != 0 {
		t.Fatalf("an unconnected pod has %d containers", n)
	}
	if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}
	plan()
	live := serve()
	if len(live) != 1 {
		t.Fatalf("a woken pod has %d containers", len(live))
	}
	readyOnHost(t, pool, e, live[0])
	edge := uuid.New()
	if err := e.HoldContainers(t.Context(), edge, live); err != nil {
		t.Fatal(err)
	}
	plan()
	if err := e.ReleaseContainers(t.Context(), edge, live); err != nil {
		t.Fatal(err)
	}
	plan()
	if n := len(serve()); n != 1 {
		t.Fatalf("a warm container was drained; %d live", n)
	}
	age(t, pool, live[0], 301*time.Second)
	plan()
	if n := len(serve()); n != 0 {
		t.Fatalf("a pod idle past keep_warm kept %d containers", n)
	}

	if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}
	plan()
	live = serve()
	if len(live) != 1 {
		t.Fatalf("a pod woken again has %d containers", len(live))
	}
	readyOnHost(t, pool, e, live[0])
	plan()
	if _, err := e.StopContainer(t.Context(), CallerUser, f.workspace, live[0]); err != nil {
		t.Fatal(err)
	}
	plan()
	if n := len(serve()); n != 0 {
		t.Fatalf("stopping a woken pod's container started %d more", n)
	}
	if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}
	if _, err := e.StopContainer(t.Context(), CallerUser, f.workspace, live[0]); err != nil {
		t.Fatal(err)
	}
	plan()
	if n := len(serve()); n != 1 {
		t.Fatalf("repeating a stop cancelled a later wake, got %d containers", n)
	}

	if err := e.ScalePod(t.Context(), f.workspace, f.workload, 2); err != nil {
		t.Fatalf("scale: %v", err)
	}
	plan()
	if n := len(serve()); n != 2 {
		t.Fatalf("a pod scaled to 2 has %d", n)
	}
	if err := e.ScalePod(t.Context(), f.workspace, f.workload, 0); err != nil {
		t.Fatal(err)
	}
	plan()
	if n := len(serve()); n != 0 {
		t.Fatalf("a pod scaled to 0 has %d", n)
	}

	if _, err := pool.Exec(t.Context(), "update pod_states set replicas = null"); err != nil {
		t.Fatal(err)
	}
	if err := e.ParkPod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}
	plan()
	if n := len(serve()); n != 0 {
		t.Fatalf("a parked pod has %d", n)
	}
	view, err := e.PodView(t.Context(), f.workspace, f.workload, func(apitypes.WorkloadSpec) (bool, error) { return false, nil })
	if err != nil || view.Phase != apitypes.DevboxPhaseStopping {
		t.Fatalf("stopping view = %+v, %v", view, err)
	}
	if _, err := pool.Exec(t.Context(), "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where state = 'draining'"); err != nil {
		t.Fatal(err)
	}
	view, err = e.PodView(t.Context(), f.workspace, f.workload, func(apitypes.WorkloadSpec) (bool, error) { return false, nil })
	if err != nil || view.Phase != apitypes.DevboxPhaseStopped {
		t.Fatalf("parked view = %+v, %v", view, err)
	}
	if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
		t.Fatal(err)
	}
	if view, err = e.PodView(t.Context(), f.workspace, f.workload, func(apitypes.WorkloadSpec) (bool, error) { return false, nil }); err != nil || view.Phase != apitypes.DevboxPhaseQueued {
		t.Fatalf("woken view = %+v, %v", view, err)
	}
	plan()
	if n := len(serve()); n != 1 {
		t.Fatalf("a woken pod has %d", n)
	}

	on := deployedPod(t, pool, "devbox", -1)
	plan()
	var never int
	if err := pool.QueryRow(t.Context(), "select count(*) from containers where release_id = $1 and state = 'pending' and keep_warm_seconds is null", on.release).Scan(&never); err != nil || never != 1 {
		t.Fatalf("always-on pod has %d never-idle containers, %v", never, err)
	}
	if err := e.ScalePod(t.Context(), on.workspace, on.workload, 0); err == nil {
		t.Fatal("an always-on pod scaled to zero")
	}
	if err := e.ScalePod(t.Context(), on.workspace, on.workload, 2); err != nil {
		t.Fatal(err)
	}
	plan()
	if states := containerStates(t, pool, on.release); states[ContainerPending] != 2 {
		t.Fatalf("an always-on pod scaled to 2 has %v", states)
	}
	host := newHost(t, pool)
	dbtest.Exec(t, pool, `update containers set state = 'starting', host_id = $1, assigned_at = now()
where id = (select id from containers where release_id = $2 and state = 'pending' order by id limit 1)`, host, on.release)
	failedHost, failed := placedContainer(t, pool, on, ContainerStarting, 1)
	exited(t, e, uuid.UUID(failedHost), failed, ContainerExit{Reason: StopCrashed, Message: "exit code 3"})
	if err := e.ParkPod(t.Context(), on.workspace, on.workload); err != nil {
		t.Fatal(err)
	}
	states := containerStates(t, pool, on.release)
	if states[ContainerPending] != 0 || states[ContainerStarting] != 0 || states[ContainerDraining] != 1 {
		t.Fatalf("after a stop the containers are %v; want the starting one draining and none pending", states)
	}
	commands, err := e.HostCommands(t.Context(), compute.HostID(host))
	if err != nil || len(commands.Stop) != 1 || len(commands.Start) != 0 {
		t.Fatalf("host commands after a stop: %+v, %v; want one stop", commands, err)
	}
	dbtest.Exec(t, pool, "update containers set stopped_at = now() - interval '1 hour' where state = 'stopped'")
	plan()
	if states := containerStates(t, pool, on.release); states[ContainerPending] != 0 {
		t.Fatalf("a stopped always-on pod has %v", states)
	}
	if _, err := e.WakePod(t.Context(), on.workspace, on.workload); err != nil {
		t.Fatal(err)
	}
	plan()
	if states := containerStates(t, pool, on.release); states[ContainerPending] != 1 {
		t.Fatalf("a woken always-on pod has %v, want one pending", states)
	}
}

func TestAWokenPodKeepsItsContainerUntilAConnectionHasIt(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "pod", 60)
	wake := func() ContainerID {
		t.Helper()
		if _, err := e.WakePod(t.Context(), f.workspace, f.workload); err != nil {
			t.Fatal(err)
		}
		planPods(t, e)
		id := dbtest.One[uuid.UUID](t, pool, "select id from containers where release_id = $1 and state = 'pending'", f.release)
		readyOnHost(t, pool, e, ContainerID(id))
		planPods(t, e)
		planPods(t, e)
		return ContainerID(id)
	}

	container := wake()
	if state := containerState(t, pool, uuid.UUID(container)); state != ContainerReady {
		t.Fatalf("a woken pod's container is %s before the connection that woke it has it; want ready", state)
	}
	edge := uuid.New()
	if err := e.HoldContainers(t.Context(), edge, []ContainerID{container}); err != nil {
		t.Fatal(err)
	}
	planPods(t, e)
	planPods(t, e)
	if state := containerState(t, pool, uuid.UUID(container)); state != ContainerReady {
		t.Fatalf("a pod's container is %s while a connection holds it; want ready", state)
	}
	if err := e.ReleaseContainers(t.Context(), edge, []ContainerID{container}); err != nil {
		t.Fatal(err)
	}
	age(t, pool, container, 61*time.Second)
	planPods(t, e)
	if state := containerState(t, pool, uuid.UUID(container)); state != ContainerDraining {
		t.Fatalf("a pod has a %s container once idle past keep_warm after its connection ended; want draining", state)
	}
	dbtest.Exec(t, pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", uuid.UUID(container))

	quick := wake()
	if err := e.ReleaseContainers(t.Context(), edge, []ContainerID{quick}); err != nil {
		t.Fatal(err)
	}
	age(t, pool, quick, 61*time.Second)
	planPods(t, e)
	if state := containerState(t, pool, uuid.UUID(quick)); state != ContainerDraining {
		t.Fatalf("after a connection shorter than the first lease renewal the pod is %s, want draining", state)
	}
	dbtest.Exec(t, pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", uuid.UUID(quick))

	unmet := wake()
	dbtest.Exec(t, pool, "update pod_states set woken_at = now() - make_interval(secs => $2) where workload_id = $1",
		f.workload, (podWakeWindow + time.Second).Seconds())
	age(t, pool, unmet, 61*time.Second)
	planPods(t, e)
	if state := containerState(t, pool, uuid.UUID(unmet)); state != ContainerDraining {
		t.Fatalf("a woken pod nothing connected to has a %s container past the wake window; want draining", state)
	}
}

func settlePods(t *testing.T, e *Execution) {
	t.Helper()
	planPods(t, e)
	planPods(t, e)
}

func pendingPod(t *testing.T, e *Execution, release uuid.UUID) uuid.UUID {
	t.Helper()
	return dbtest.One[uuid.UUID](t, e.pool, "select id from containers where release_id = $1 and state = 'pending'", release)
}

func redeployPod(t *testing.T, keepWarm int, withDisk, connected bool) (*Execution, releaseFixture, releaseFixture, uuid.UUID) {
	t.Helper()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	spec := fmt.Sprintf(podSpec, keepWarm, "pod")
	if withDisk {
		const disk = `"disks": [{"name": "data", "size_bytes": 1073741824, "mount_path": "/data"}], "pod":`
		spec = strings.Replace(spec, `"pod":`, disk, 1)
	}
	old := deployedWorkload(t, pool, "tools", "pod", "web", spec)
	if _, err := e.WakePod(t.Context(), old.workspace, old.workload); err != nil {
		t.Fatal(err)
	}
	settlePods(t, e)
	first := pendingPod(t, e, old.release)
	readyOnHost(t, pool, e, ContainerID(first))
	if connected {
		if err := e.HoldContainers(t.Context(), uuid.New(), []ContainerID{ContainerID(first)}); err != nil {
			t.Fatal(err)
		}
	}
	settlePods(t, e)
	next := newVersion(t, pool, old, spec)
	dbtest.Exec(t, pool, "update workloads set active_release_id = $1 where id = $2", next.release, next.workload)
	settlePods(t, e)
	return e, old, next, first
}

func TestAPodWithADiskRunsItsLastReleaseWhenTheNewOneCannotStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		tookDisk  bool
		keepWarm  int
		connected bool
	}{
		{"always on, failing before it asks for the disk", false, -1, false},
		{"always on, failing after it took the disk", true, -1, false},
		{"connected, failing after it took the disk", true, 600, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, old, next, first := redeployPod(t, tc.keepWarm, true, tc.connected)
			pool := e.pool
			for attempt := range StartFailureLimit {
				host := newHost(t, pool)
				starting := pendingPod(t, e, next.release)
				dbtest.Exec(t, pool, "update containers set state = 'starting', host_id = $2, assigned_at = now() where id = $1", starting, host)
				if tc.tookDisk && attempt == 0 {
					if err := e.AwaitDisk(t.Context(), compute.HostID(host), ContainerID(starting)); err != nil {
						t.Fatal(err)
					}
					settlePods(t, e)
					dbtest.Exec(t, pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1 and state = 'draining'", first)
				}
				exited(t, e, host, ContainerID(starting), ContainerExit{Reason: StopCrashed, Message: "exit code 127: command not found"})
				dbtest.Exec(t, pool, "update containers set stopped_at = now() - interval '1 hour' where id = $1", starting)
				settlePods(t, e)
				if tc.tookDisk && attempt < StartFailureLimit-1 {
					if live := containerStates(t, pool, old.release); live[ContainerPending]+live[ContainerStarting] != 0 {
						t.Fatalf("the replaced release has %v while the new one is still being tried; want it to stay out of the disk's way", live)
					}
				}
			}
			if live := containerStates(t, pool, next.release); live[ContainerStopped] != StartFailureLimit || len(live) != 1 {
				t.Fatalf("the release that cannot start has %v; want %d stopped containers and nothing else", live, StartFailureLimit)
			}
			if !tc.tookDisk {
				if state := containerState(t, pool, first); state != ContainerReady {
					t.Fatalf("the replaced release's container is %s after the new release failed before it asked for the disk; want ready", state)
				}
				return
			}
			if state := containerState(t, pool, first); state != ContainerStopped {
				t.Fatalf("the replaced release's first container is %s; want stopped for the handover", state)
			}
			back := pendingPod(t, e, old.release)
			readyOnHost(t, pool, e, ContainerID(back))
			settlePods(t, e)
			if state := containerState(t, pool, back); state != ContainerReady {
				t.Fatalf("the release that last ran has a %s container after the new one stopped starting; want ready", state)
			}
		})
	}
}

func TestARedeployedPodHandsOverToItsNewRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		keepWarm int
		disk     bool
	}{
		{"a pod keeps serving until its new release is ready", 600, false},
		{"a pod with a disk gives it up once the new release waits for it", 600, true},
		{"an always-on pod with a disk gives it up once the new release waits for it", -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, _, next, first := redeployPod(t, tc.keepWarm, tc.disk, false)
			pool := e.pool
			if state := containerState(t, pool, first); state != ContainerReady {
				t.Fatalf("after the redeploy the replaced release's container is %s; want it serving", state)
			}
			started := containerStates(t, pool, next.release)
			if started[ContainerPending] != 1 {
				t.Fatalf("after the redeploy the new release has %v; want one pending container", started)
			}
			second := pendingPod(t, e, next.release)
			settlePods(t, e)
			if state := containerState(t, pool, second); state != ContainerPending {
				t.Fatalf("the new release's container is %s while it waits for a host; want it kept", state)
			}
			if !tc.disk {
				readyOnHost(t, pool, e, ContainerID(second))
			} else {
				host := newHost(t, pool)
				dbtest.Exec(t, pool, "update containers set state = 'starting', host_id = $2, assigned_at = now() where id = $1", second, host)
				settlePods(t, e)
				if state := containerState(t, pool, first); state != ContainerReady {
					t.Fatalf("the replaced release's container is %s while the new one fetches its image; want it serving", state)
				}
				if err := e.AwaitDisk(t.Context(), compute.HostID(host), ContainerID(second)); err != nil {
					t.Fatal(err)
				}
				settlePods(t, e)
				if state := containerState(t, pool, first); state != ContainerDraining {
					t.Fatalf("the replaced release's container is %s once the new one waits for the disk; want draining", state)
				}
				dbtest.Exec(t, pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", first)
				if err := e.queries.MarkContainerReady(t.Context(), second); err != nil {
					t.Fatal(err)
				}
			}
			settlePods(t, e)
			if state := containerState(t, pool, first); state == ContainerReady {
				t.Fatal("the replaced release's container still runs beside the ready new one")
			}
			if state := containerState(t, pool, second); state != ContainerReady {
				t.Fatalf("the new release's container is %s; want ready", state)
			}
		})
	}
}

func TestSnapshotsAreReportedOnceByTheirHost(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "sandbox", 600)
	inst, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil); err == nil {
		t.Fatal("a pending container was snapshotted")
	}
	fn := deployedFunction(t, pool, `{}`)
	plain := readyContainer(t, pool, fn, newHost(t, pool), time.Minute)
	if _, err := e.CreateSnapshot(t.Context(), CallerUser, fn.workspace, ContainerID(plain), nil); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("snapshot of a plain function: %v", err)
	}
	host := readyOnHost(t, pool, e, inst.ID)
	snap, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil)
	if err != nil || snap.State != apitypes.MemorySnapshotStatePending {
		t.Fatalf("snapshot = %+v, %v", snap, err)
	}
	cmds, err := e.HostCommands(t.Context(), compute.HostID(host))
	if err != nil || len(cmds.Snapshot) != 1 || cmds.Snapshot[0].Snapshot != snap.ID {
		t.Fatalf("commands = %+v, %v", cmds.Snapshot, err)
	}
	if err := e.CompleteSnapshot(t.Context(), compute.HostID(uuid.New()), SnapshotOutcome{Snapshot: snap.ID, Container: inst.ID, Failure: "x"}); err == nil {
		t.Fatal("another host completed the snapshot")
	}
	if err := e.CompleteSnapshot(t.Context(), compute.HostID(host), SnapshotOutcome{
		Snapshot: snap.ID, Container: inst.ID, Failure: "the sandbox did not save",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := e.Snapshot(t.Context(), snap.ID)
	if err != nil || got.State != apitypes.MemorySnapshotStateFailed {
		t.Fatalf("snapshot = %+v, %v", got, err)
	}
	if failure := SnapshotFailure(got); apitypes.CodeOf(failure) != apitypes.Conflict {
		t.Fatalf("failure = %v", failure)
	}
	if err := e.CompleteSnapshot(t.Context(), compute.HostID(host), SnapshotOutcome{Snapshot: snap.ID, Container: inst.ID, SizeBytes: 1, SHA256: strings.Repeat("a", 64)}); err == nil {
		t.Fatal("a finished snapshot was completed again")
	}

	stored, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CompleteSnapshot(t.Context(), compute.HostID(host), SnapshotOutcome{Snapshot: stored.ID, Container: inst.ID, SizeBytes: 10, SHA256: strings.Repeat("b", 64)}); err != nil {
		t.Fatal(err)
	}
	restored, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Snapshot: &stored.ID})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	restore, err := e.RestoreFor(t.Context(), restored.ID)
	if err != nil || restore == nil || restore.Snapshot != stored.ID || restore.Automatic {
		t.Fatalf("restore = %+v, %v", restore, err)
	}
}

func TestSSHCertificatesAreSignedByTheWorkspaceAuthority(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	f := deployedPod(t, pool, "devbox", 1800)
	keys := NewSSHKeys(pool, plainSealer{})
	_, authority, err := keys.Authority(t.Context(), f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	_, again, err := keys.Authority(t.Context(), f.workspace)
	if err != nil || again != authority {
		t.Fatalf("authority changed: %v", err)
	}
	_, theirs, err := keys.Authority(t.Context(), deployedFunction(t, pool, `{}`).workspace)
	if err != nil || theirs == authority {
		t.Fatalf("another workspace shares the authority: %v", err)
	}
	signer, err := ssh.ParsePrivateKey([]byte(testUserKey))
	if err != nil {
		t.Fatal(err)
	}
	public := string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	cert, err := keys.Sign(t.Context(), f.workspace, "user:test", public)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(cert.Line))
	if err != nil {
		t.Fatal(err)
	}
	ca, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authority))
	if err != nil {
		t.Fatal(err)
	}
	checker := ssh.CertChecker{IsUserAuthority: func(k ssh.PublicKey) bool { return string(k.Marshal()) == string(ca.Marshal()) }}
	c, ok := parsed.(*ssh.Certificate)
	if !ok || checker.CheckCert(SSHPrincipal, c) != nil || c.ValidBefore != unixSeconds(cert.ExpiresAt) {
		t.Fatalf("certificate does not verify for root until its expiry %s: %+v", cert.ExpiresAt, c)
	}
	if _, err := keys.Sign(t.Context(), f.workspace, "user:test", "ssh-rsa AAAA"); err == nil {
		t.Fatal("a non-ed25519 key was signed")
	}
	ws := identity.Workspace{ID: f.workspace, Name: "ws"}
	hosts, _, err := keys.Hosts(t.Context(), ws, SSHHostFilter{}, "", 10)
	if err != nil || len(hosts) != 1 || hosts[0].Alias != "lazycloud-ws-tools-web" || hosts[0].Role != apitypes.PodRoleDevbox || hosts[0].PublicKey == "" {
		t.Fatalf("hosts = %+v, %v", hosts, err)
	}
	pem, public2, err := keys.HostKey(t.Context(), f.workload)
	if err != nil || public2 != hosts[0].PublicKey || len(pem) == 0 {
		t.Fatalf("host key = %q, %v", public2, err)
	}
}

type plainSealer struct{}

func (plainSealer) Seal(_ context.Context, binding string, value []byte) ([]byte, error) {
	return append([]byte(binding+"|"), value...), nil
}

func (plainSealer) Open(_ context.Context, binding string, blob []byte) ([]byte, error) {
	return blob[len(binding)+1:], nil
}

const testUserKey = `-----BEGIN OPENSSH PRIVATE KEY-----
b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW
QyNTUxOQAAACAvGnEDTUc4fdHk3MjJc7HCPj7aP81pIcZAQc5W0ENxEgAAAJCt9fxirfX8
YgAAAAtzc2gtZWQyNTUxOQAAACAvGnEDTUc4fdHk3MjJc7HCPj7aP81pIcZAQc5W0ENxEg
AAAEB8pXQ0j+M3l0eYkqsmqUgW6v4G6ExUm7h2vqC4M3wPOS8acQNNRzh90eTcyMlzscI+
Ptp/zWkhxkBBzlbQQ3ESAAAAB3Rlc3RrZXkBAgMEBQY=
-----END OPENSSH PRIVATE KEY-----
`
