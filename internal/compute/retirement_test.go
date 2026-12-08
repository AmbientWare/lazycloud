package compute_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func cloudHost(t *testing.T, o owners, market compute.Market, instance string) compute.HostID {
	t.Helper()
	return compute.NewTestHost(t, o.pool, compute.TestHost{
		Provider: compute.ProviderAWS, Market: market, Region: "us-east-2", Zone: "us-east-2a", InstanceID: instance,
	})
}

func idleFor(t *testing.T, o owners, host compute.HostID, ago time.Duration) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - make_interval(secs => $2) where id = $1", uuid.UUID(host), ago.Seconds())
}

func terminated(e *ec2fake.Emulator) []string {
	var out []string
	for _, c := range e.Calls("TerminateInstances") {
		out = append(out, ec2fake.List(c.Form, "InstanceId")...)
	}
	slices.Sort(out)
	return out
}

func TestIdleHostsLeaveOnlyBeyondTheWarmTargetAndTerminate(t *testing.T) {
	t.Parallel()
	o, emulator, ec2 := reserveFleet(t)
	for n := 1; n <= 4; n++ {
		ec2.Add(ec2fake.Instance{ID: fmt.Sprintf("i-0000000000000a00%d", n), State: "running"}, "")
	}
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	oldest := cloudHost(t, o, compute.MarketSpot, "i-0000000000000a001")
	idle := cloudHost(t, o, compute.MarketSpot, "i-0000000000000a002")
	busy := cloudHost(t, o, compute.MarketSpot, "i-0000000000000a003")
	other := cloudHost(t, o, compute.MarketOnDemand, "i-0000000000000a004")
	idleFor(t, o, oldest, 48*time.Hour)
	idleFor(t, o, idle, 24*time.Hour)
	idleFor(t, o, busy, 48*time.Hour)
	idleFor(t, o, other, 48*time.Hour)
	dbtest.Exec(t, o.pool, `
insert into containers (id, workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
values (uuidv7(interval '-1 hour'), $1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1500, 1 << 28, now(), now())`, dev, newRelease(t, o.pool, dev, `{}`), uuid.UUID(busy))

	if result := plan(t, o); result.Drained != 2 {
		t.Fatalf("plan %+v, want two hosts drained", result)
	}
	if result := actuate(t, o); result.Terminated != 2 {
		t.Fatalf("actuate %+v, want the two drained hosts terminated", result)
	}
	if got := terminated(emulator); !slices.Equal(got, []string{"i-0000000000000a001", "i-0000000000000a002"}) {
		t.Fatalf("terminated %v, want the hosts idle past the wait beyond the warm target", got)
	}
	for host, want := range map[compute.HostID]compute.Phase{
		oldest: compute.PhaseTerminating, idle: compute.PhaseTerminating, busy: compute.PhaseReady, other: compute.PhaseReady,
	} {
		if phase, _ := hostPhase(t, o.pool, host); phase != string(want) {
			t.Errorf("host %s is %s, want %s", host, phase, want)
		}
	}
}

func TestReconcileFollowsWhatEC2Reports(t *testing.T) {
	t.Parallel()
	t.Run("hosts and the instances no host records", func(t *testing.T) {
		t.Parallel()
		o, emulator, _ := launchFleet(t, compute.Fleet{})
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		gone := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseTerminating, Region: "us-east-2", InstanceID: "i-0000000000000b001"})
		vanished := cloudHost(t, o, compute.MarketSpot, "i-0000000000000b002")
		dbtest.Exec(t, o.pool, "update hosts set launched_at = now() - interval '1 day' where id = $1", uuid.UUID(vanished))
		slow := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseProvisioning, Region: "us-east-2", InstanceID: "i-0000000000000b003"})
		dbtest.Exec(t, o.pool, "update hosts set launched_at = now() - interval '1 day' where id = $1", uuid.UUID(slow))
		starting := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseProvisioning, Region: "us-east-2", InstanceID: "i-0000000000000b004"})
		stopped := cloudHost(t, o, compute.MarketOnDemand, "i-0000000000000b007")
		reclaimed := cloudHost(t, o, compute.MarketSpot, "i-0000000000000b009")
		if err := o.compute.ReportInterruption(t.Context(), reclaimed, "spot", time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		unanswered := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseRequested, Region: "us-east-2"})
		// EC2 no longer lists an instance long after it terminated it.
		forgotten := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseDeleted, Region: "us-east-2", InstanceID: "i-0000000000000b00b"})
		dbtest.Exec(t, o.pool, "update hosts set launched_at = now() - interval '30 days', phase_at = now() - interval '29 days' where id = $1", uuid.UUID(forgotten))
		for _, host := range []compute.HostID{gone, vanished, slow, stopped, reclaimed, forgotten} {
			dbtest.Exec(t, o.pool, `
insert into block_volumes (workspace_id, region, zone, size_gib, target_gib, iops, throughput, state, attach_host_id)
values ($1, 'us-east-2', 'us-east-2a', 20, 20, 3000, 125, 'released', $2)`, dev, uuid.UUID(host))
		}
		w := runningAttempt(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), vanished)
		tags := func(host string) map[string]string {
			return map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": host, "Name": "lazycloud"}
		}
		var mu sync.Mutex
		ended := map[string]bool{}
		shutDown := false
		emulator.On("DescribeInstances", func(call ec2fake.Call) ec2fake.Reply {
			if !strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
				return ec2fake.DescribeInstancesReply()
			}
			mu.Lock()
			defer mu.Unlock()
			state := func(id, s string) string {
				if ended[id] && shutDown {
					return "terminated"
				}
				if ended[id] {
					return "shutting-down"
				}
				return s
			}
			return ec2fake.DescribeInstancesReply(
				ec2fake.ListedInstance{ID: "i-0000000000000b003", State: state("i-0000000000000b003", "running"), Tags: tags(slow.String())},
				ec2fake.ListedInstance{ID: "i-0000000000000b004", State: "running", Tags: tags(starting.String())},
				ec2fake.ListedInstance{ID: "i-0000000000000b005", State: state("i-0000000000000b005", "running"), Tags: tags(uuid.NewString())},
				ec2fake.ListedInstance{ID: "i-0000000000000b006", State: "pending", Tags: tags(unanswered.String())},
				ec2fake.ListedInstance{ID: "i-0000000000000b007", State: state("i-0000000000000b007", "stopped"), Tags: tags(stopped.String())},
				ec2fake.ListedInstance{ID: "i-0000000000000b008", State: "terminated", Tags: tags(uuid.NewString())},
				ec2fake.ListedInstance{ID: "i-0000000000000b009", State: "terminated", Tags: tags(reclaimed.String())},
				ec2fake.ListedInstance{ID: "i-0000000000000b00a", State: state("i-0000000000000b00a", "running"), Tags: tags(starting.String())},
			)
		})
		emulator.On("TerminateInstances", func(call ec2fake.Call) ec2fake.Reply {
			mu.Lock()
			for _, id := range ec2fake.List(call.Form, "InstanceId") {
				ended[id] = true
			}
			mu.Unlock()
			return terminateInstancesReply(call)
		})

		if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		for _, call := range emulator.Calls("DescribeInstances") {
			if call.Form.Get("Filter.1.Name") != "instance-id" &&
				(call.Form.Get("Filter.1.Name") != "tag:lazycloud:fleet" || call.Form.Get("Filter.1.Value.1") != "lazycloud-test") {
				t.Fatalf("DescribeInstances call %v, want it filtered by the fleet tag or by instance id", call.Form)
			}
		}
		if got, want := terminated(emulator), []string{"i-0000000000000b005", "i-0000000000000b00a"}; !slices.Equal(got, want) {
			t.Fatalf("reconcile terminated %v, want the orphans %v", got, want)
		}
		expect := func(want map[compute.HostID]compute.Phase, failures map[compute.HostID]compute.Failure) {
			t.Helper()
			for host, phase := range want {
				got, failure := hostPhase(t, o.pool, host)
				wantFailure := failures[host]
				if got != string(phase) || (failure == nil) != (wantFailure == "") || (failure != nil && *failure != string(wantFailure)) {
					t.Errorf("host %s is %s (%v), want %s (%s)", host, got, failure, phase, wantFailure)
				}
			}
		}
		failures := map[compute.HostID]compute.Failure{
			vanished: compute.FailureProviderGone, slow: compute.FailureBootstrapTimedOut, stopped: compute.FailureProviderStopped,
		}
		expect(map[compute.HostID]compute.Phase{
			gone: compute.PhaseDeleted, vanished: compute.PhaseFailed, reclaimed: compute.PhaseDeleted, slow: compute.PhaseTerminating,
			starting: compute.PhaseBooting, stopped: compute.PhaseTerminating, unanswered: compute.PhaseRequested,
		}, failures)
		instanceTerminated := func(want map[compute.HostID]bool) {
			t.Helper()
			for host, terminated := range want {
				if got, err := compute.InstanceTerminated(t.Context(), o.pool, host); err != nil || got != terminated {
					t.Errorf("host %s instance terminated: %v %v, want %v", host, got, err, terminated)
				}
			}
		}
		instanceTerminated(map[compute.HostID]bool{
			gone: false, vanished: true, reclaimed: true, forgotten: true, slow: false, stopped: false, starting: false,
		})
		assertRetried(t, o.pool, w)

		if r := actuate(t, o); r.Terminated != 2 {
			t.Fatalf("actuate %+v, want the timed-out and stopped instances terminated", r)
		}
		if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		if got, want := terminated(emulator), []string{"i-0000000000000b003", "i-0000000000000b005", "i-0000000000000b007", "i-0000000000000b00a"}; !slices.Equal(got, want) {
			t.Fatalf("terminated %v, want each of %v once", got, want)
		}
		expect(map[compute.HostID]compute.Phase{slow: compute.PhaseFailed, stopped: compute.PhaseFailed}, failures)
		instanceTerminated(map[compute.HostID]bool{slow: false, stopped: false})
		mu.Lock()
		shutDown = true
		mu.Unlock()
		if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		instanceTerminated(map[compute.HostID]bool{slow: true, stopped: true, gone: false})
	})

	t.Run("a host that never enrolls, a launch EC2 does not list yet and an orphan in another region", func(t *testing.T) {
		t.Parallel()
		o, emulator, _ := launchFleet(t, compute.Fleet{})
		stuck := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseJoining, Region: "us-east-2", InstanceID: "i-0000000000000d001"})
		dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '1 day', launched_at = now() - interval '1 day' where id = $1", uuid.UUID(stuck))
		terminating := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseTerminating, Region: "us-east-2", InstanceID: "i-0000000000000d002"})
		fresh := cloudHost(t, o, compute.MarketSpot, "i-0000000000000d003")
		dbtest.Exec(t, o.pool, "update hosts set launched_at = now() where id = $1", uuid.UUID(fresh))
		tags := func(host string) map[string]string {
			return map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": host}
		}
		emulator.On("DescribeInstances", func(call ec2fake.Call) ec2fake.Reply {
			if strings.Contains(call.Header.Get("Authorization"), "/us-west-1/") {
				return ec2fake.DescribeInstancesReply(ec2fake.ListedInstance{ID: "i-0000000000000d004", State: "running", Tags: tags(uuid.NewString())})
			}
			return ec2fake.DescribeInstancesReply(
				ec2fake.ListedInstance{ID: "i-0000000000000d001", State: "running", Tags: tags(stuck.String())},
				ec2fake.ListedInstance{ID: "i-0000000000000d002", State: "running", Tags: tags(terminating.String())},
			)
		})
		emulator.On("TerminateInstances", terminateInstancesReply)
		if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		if phase, failure := hostPhase(t, o.pool, stuck); phase != string(compute.PhaseTerminating) || failure == nil || *failure != string(compute.FailureEnrollment) {
			t.Errorf("joining host past the boot timeout is %s (%v), want terminating with %s", phase, failure, compute.FailureEnrollment)
		}
		if phase, _ := hostPhase(t, o.pool, terminating); phase != string(compute.PhaseTerminating) {
			t.Errorf("host whose instance still runs is %s, want terminating", phase)
		}
		if phase, _ := hostPhase(t, o.pool, fresh); phase != string(compute.PhaseReady) {
			t.Errorf("host launched just now that EC2 does not list yet is %s, want ready", phase)
		}
		if got := terminated(emulator); !slices.Equal(got, []string{"i-0000000000000d004"}) {
			t.Fatalf("reconcile terminated %v, want the orphan in us-west-1 alone", got)
		}
		actuate(t, o)
		if got := terminated(emulator); !slices.Contains(got, "i-0000000000000d001") {
			t.Fatalf("terminated %v, want the instance that never enrolled among them", got)
		}
	})

	t.Run("reserves and the Spot requests no reserve records", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		stopped := reserve(t, o, compute.PhaseStopped, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000e001")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e001", State: "stopped", Hibernation: true}, stopped.String())
		settling := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000e002")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e002", State: "stopped"}, settling.String())
		dbtest.Exec(t, o.pool, "update hosts set stop_requested_at = now() where id = $1", uuid.UUID(settling))
		outage := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000e008")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e008", State: "stopped"}, outage.String())
		for _, column := range []string{"phase_at", "stop_requested_at", "force_stop_at"} {
			ago(t, o, outage, column, 24*time.Hour)
		}
		preparing := reserve(t, o, compute.PhasePreparing, compute.MarketSpot, compute.ReserveStop, "i-0000000000000e003")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e003", State: "stopped"}, preparing.String())
		woken := reserve(t, o, compute.PhaseStopped, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000e004")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e004", State: "running", Launched: time.Now().Add(-24 * time.Hour)}, woken.String())
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e005", State: "running", SpotRequest: "sir-0000e005"}, uuid.NewString())
		ec2.AddRequest(ec2fake.SpotRequest{ID: "sir-0000e005", State: "active", Instance: "i-0000000000000e005"}, uuid.NewString())
		live := reserve(t, o, compute.PhaseStopped, compute.MarketSpot, compute.ReserveStop, "i-0000000000000e006")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e006", State: "stopped", SpotRequest: "sir-0000e006"}, live.String())
		ec2.AddRequest(ec2fake.SpotRequest{ID: "sir-0000e006", State: "disabled", Instance: "i-0000000000000e006"}, live.String())
		dbtest.Exec(t, o.pool, "update hosts set spot_request_id = 'sir-0000e006' where id = $1", uuid.UUID(live))
		ec2.AddRequest(ec2fake.SpotRequest{ID: "sir-0000e007", State: "open"}, live.String())

		if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		for host, want := range map[compute.HostID]compute.Phase{
			stopped: compute.PhaseStopped, settling: compute.PhaseStopping, outage: compute.PhaseStopping,
			preparing: compute.PhaseTerminating, woken: compute.PhaseTerminating, live: compute.PhaseStopped,
		} {
			if phase, _ := hostPhase(t, o.pool, host); phase != string(want) {
				t.Errorf("host %s is %s, want %s", host, phase, want)
			}
		}
		if _, failure := hostPhase(t, o.pool, preparing); failure == nil || *failure != string(compute.FailureProviderStopped) {
			t.Errorf("preparing host failure %v, want provider_stopped", failure)
		}
		actuate(t, o)
		if phase, _ := hostPhase(t, o.pool, outage); phase != string(compute.PhaseStopped) {
			t.Errorf("reserve EC2 stopped while the scheduler was down is %s, want stopped", phase)
		}
		for id, want := range map[string]string{
			"i-0000000000000e001": "stopped", "i-0000000000000e003": "shutting-down", "i-0000000000000e004": "shutting-down",
			"i-0000000000000e005": "shutting-down", "i-0000000000000e006": "stopped",
		} {
			if s := ec2.Get(id).State; s != want {
				t.Errorf("instance %s is %s, want %s", id, s, want)
			}
		}
		for request, want := range map[string]string{"sir-0000e005": "cancelled", "sir-0000e007": "cancelled", "sir-0000e006": "disabled"} {
			if s := ec2.Request(request).State; s != want {
				t.Errorf("request %s is %s, want %s", request, s, want)
			}
		}
	})
}
