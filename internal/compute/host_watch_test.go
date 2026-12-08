package compute_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

type hostPass struct {
	name string
	run  func(*testing.T, owners)
}

func hostPasses() []hostPass {
	return []hostPass{
		{name: "on a reconcile", run: func(t *testing.T, o owners) {
			t.Helper()
			if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "on the watch of silent hosts", run: func(t *testing.T, o owners) {
			t.Helper()
			watch(t, o)
		}},
	}
}

func watch(t *testing.T, o owners) compute.HostWatch {
	t.Helper()
	result, err := o.compute.WatchHosts(t.Context(), discard())
	if err != nil {
		t.Fatalf("watch hosts: %v", err)
	}
	return result
}

func TestASilentHostFollowsItsInstanceWithoutAReconcile(t *testing.T) {
	t.Parallel()
	silent := 2 * compute.SilentAfter

	t.Run("what EC2 reports of each silent host", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		type row struct {
			name     string
			instance string
			launched time.Duration
			reserve  bool
			want     compute.Phase
			failure  compute.Failure
			host     compute.HostID
		}
		rows := []*row{
			{name: "a terminated instance", instance: "terminated", launched: 24 * time.Hour, want: compute.PhaseFailed, failure: compute.FailureProviderGone},
			{name: "an instance shutting down", instance: "shutting-down", launched: 24 * time.Hour, want: compute.PhaseFailed, failure: compute.FailureProviderGone},
			{name: "an instance EC2 no longer lists", launched: 24 * time.Hour, want: compute.PhaseFailed, failure: compute.FailureProviderGone},
			{name: "an instance launched just now that EC2 does not list yet", want: compute.PhaseReady},
			{name: "a running instance", instance: "running", launched: 24 * time.Hour, want: compute.PhaseReady},
			{name: "a reserve's stopped instance", instance: "stopped", launched: 24 * time.Hour, reserve: true, want: compute.PhaseStopped},
		}
		for n, r := range rows {
			id := "i-0000000000000f00" + string(rune('1'+n))
			if r.reserve {
				r.host = reserve(t, o, compute.PhaseStopped, compute.MarketOnDemand, compute.ReserveStop, id)
			} else {
				r.host = cloudHost(t, o, compute.MarketOnDemand, id)
			}
			ago(t, o, r.host, "launched_at", r.launched)
			silentFor(t, o, r.host, compute.HostOnline, silent)
			if r.instance != "" {
				ec2.Add(ec2fake.Instance{ID: id, State: r.instance}, r.host.String())
			}
		}
		watch(t, o)
		for _, r := range rows {
			phase, failure := hostPhase(t, o.pool, r.host)
			if phase != string(r.want) || (failure == nil) != (r.failure == "") || (failure != nil && *failure != string(r.failure)) {
				t.Errorf("the host of %s is %s (%v), want %s (%s)", r.name, phase, failure, r.want, r.failure)
			}
		}
	})

	t.Run("a read EC2 throttles ends nothing and the next one does", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		host := cloudHost(t, o, compute.MarketOnDemand, "i-0000000000000f101")
		ago(t, o, host, "launched_at", 24*time.Hour)
		silentFor(t, o, host, compute.HostOnline, silent)
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000f101", State: "terminated"}, host.String())
		ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
			return ec2fake.Error(http.StatusServiceUnavailable, "RequestLimitExceeded", "Request limit exceeded."), call.Action == "DescribeInstances"
		}
		watch(t, o)
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseReady) {
			t.Fatalf("the host is %s after a throttled read, want ready", phase)
		}
		ec2.Refuse = nil
		watch(t, o)
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseFailed) {
			t.Fatalf("the host is %s after EC2 answered, want failed", phase)
		}
	})

	t.Run("an ended host's instance is read until EC2 terminated it, which wakes the volume it held", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		host := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseTerminating, Region: "us-east-2", InstanceID: "i-0000000000000f201"})
		dbtest.Exec(t, o.pool, "update hosts set state = 'retired', failure = 'service_lost' where id = $1", uuid.UUID(host))
		dbtest.Exec(t, o.pool, `
insert into block_volumes (workspace_id, region, zone, size_gib, target_gib, iops, throughput, state, attach_host_id)
values ($1, 'us-east-2', 'us-east-2a', 20, 20, 3000, 125, 'released', $2)`, dev, uuid.UUID(host))
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000f201", State: "shutting-down"}, host.String())
		terminated := func() bool {
			t.Helper()
			got, err := compute.InstanceTerminated(t.Context(), o.pool, host)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}

		shuttingDown := watch(t, o)
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseFailed) {
			t.Fatalf("the host is %s once its instance shuts down, want failed", phase)
		}
		if terminated() || shuttingDown.Again.IsZero() {
			t.Fatalf("instance terminated %v, watch %+v, want it unconfirmed and read again soon", terminated(), shuttingDown)
		}

		woken := dbtest.Listen(t, o.pool, database.ChannelBlockVolume)
		ec2.Set("i-0000000000000f201", func(i *ec2fake.Instance) { i.State = "terminated" })
		confirmed := watch(t, o)
		if !terminated() || !confirmed.Again.IsZero() {
			t.Fatalf("instance terminated %v, watch %+v, want it confirmed and nothing left to read", terminated(), confirmed)
		}
		woken()
	})
}
