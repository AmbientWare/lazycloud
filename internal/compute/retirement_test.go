package compute_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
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

func terminated(e *awsEmulator) []string {
	var out []string
	for _, c := range e.calls("TerminateInstances") {
		out = append(out, list(c.Form, "InstanceId")...)
	}
	slices.Sort(out)
	return out
}

func TestIdleHostsLeaveOnlyBeyondTheWarmTargetAndTerminate(t *testing.T) {
	t.Parallel()
	o, emulator, ec2 := reserveFleet(t)
	for n := 1; n <= 4; n++ {
		ec2.add(fakeInstance{ID: fmt.Sprintf("i-0000000000000a00%d", n), State: "running"}, "")
	}
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	oldest := cloudHost(t, o, compute.MarketSpot, "i-0000000000000a001")
	idle := cloudHost(t, o, compute.MarketSpot, "i-0000000000000a002")
	busy := cloudHost(t, o, compute.MarketSpot, "i-0000000000000a003")
	other := cloudHost(t, o, compute.MarketOnDemand, "i-0000000000000a004")
	idleFor(t, o, oldest, 30*time.Minute)
	idleFor(t, o, idle, 20*time.Minute)
	idleFor(t, o, busy, time.Hour)
	idleFor(t, o, other, time.Hour)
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
	o, emulator, _ := launchFleet(t, compute.Fleet{})
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	gone := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseTerminating, Region: "us-east-2", InstanceID: "i-0000000000000b001"})
	vanished := cloudHost(t, o, compute.MarketSpot, "i-0000000000000b002")
	dbtest.Exec(t, o.pool, "update hosts set launched_at = now() - interval '10 minutes' where id = $1", uuid.UUID(vanished))
	slow := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseProvisioning, Region: "us-east-2", InstanceID: "i-0000000000000b003"})
	dbtest.Exec(t, o.pool, "update hosts set launched_at = now() - interval '20 minutes' where id = $1", uuid.UUID(slow))
	starting := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseProvisioning, Region: "us-east-2", InstanceID: "i-0000000000000b004"})
	stopped := cloudHost(t, o, compute.MarketOnDemand, "i-0000000000000b007")
	reclaimed := cloudHost(t, o, compute.MarketSpot, "i-0000000000000b009")
	if err := o.compute.ReportInterruption(t.Context(), reclaimed, "spot", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	unanswered := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseRequested, Region: "us-east-2"})
	w := runningAttempt(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), vanished)
	tags := func(host string) map[string]string {
		return map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": host, "Name": "lazycloud"}
	}
	var mu sync.Mutex
	ended := map[string]bool{}
	emulator.on("DescribeInstances", func(call awsCall) awsReply {
		if !strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
			return describeInstancesReply()
		}
		mu.Lock()
		defer mu.Unlock()
		state := func(id, s string) string {
			if ended[id] {
				return "shutting-down"
			}
			return s
		}
		return describeInstancesReply(
			ec2Instance{ID: "i-0000000000000b003", State: state("i-0000000000000b003", "running"), Tags: tags(slow.String())},
			ec2Instance{ID: "i-0000000000000b004", State: "running", Tags: tags(starting.String())},
			ec2Instance{ID: "i-0000000000000b005", State: state("i-0000000000000b005", "running"), Tags: tags(uuid.NewString())},
			ec2Instance{ID: "i-0000000000000b006", State: "pending", Tags: tags(unanswered.String())},
			ec2Instance{ID: "i-0000000000000b007", State: state("i-0000000000000b007", "stopped"), Tags: tags(stopped.String())},
			ec2Instance{ID: "i-0000000000000b008", State: "terminated", Tags: tags(uuid.NewString())},
			ec2Instance{ID: "i-0000000000000b009", State: "terminated", Tags: tags(reclaimed.String())},
			ec2Instance{ID: "i-0000000000000b00a", State: state("i-0000000000000b00a", "running"), Tags: tags(starting.String())},
		)
	})
	emulator.on("TerminateInstances", func(call awsCall) awsReply {
		mu.Lock()
		for _, id := range list(call.Form, "InstanceId") {
			ended[id] = true
		}
		mu.Unlock()
		return terminateInstancesReply(call)
	})

	if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
		t.Fatal(err)
	}
	describe := emulator.calls("DescribeInstances")
	if len(describe) != len(fleetNetworks()) {
		t.Fatalf("DescribeInstances %d times, want once per configured region", len(describe))
	}
	for _, call := range describe {
		if call.Form.Get("Filter.1.Name") != "tag:lazycloud:fleet" || call.Form.Get("Filter.1.Value.1") != "lazycloud-test" {
			t.Fatalf("DescribeInstances call %v, want it filtered by the fleet tag", call.Form)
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
}

func TestReconcileSparesALaunchRecordedWhileItListsEC2(t *testing.T) {
	o, emulator, _ := launchFleet(t, compute.Fleet{})
	host := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseRequested, Region: "us-east-2"})
	const instance = "i-0000000000000b101"
	emulator.on("DescribeInstances", func(call awsCall) awsReply {
		if !strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
			return describeInstancesReply()
		}
		if _, err := o.pool.Exec(context.Background(), "update hosts set phase = 'provisioning', instance_id = $2, launched_at = now() where id = $1",
			uuid.UUID(host), instance); err != nil {
			t.Error(err)
		}
		return describeInstancesReply(ec2Instance{ID: instance, State: "pending",
			Tags: map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": uuid.UUID(host).String()}})
	})
	emulator.on("TerminateInstances", terminateInstancesReply)
	if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
		t.Fatal(err)
	}
	if got := terminated(emulator); len(got) > 0 {
		t.Fatalf("terminated %v, the instance its host recorded", got)
	}
}
