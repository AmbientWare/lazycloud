package compute_test

import (
	"fmt"
	"net/http"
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

func reserveFleet(t *testing.T) (owners, *ec2fake.Emulator, *ec2fake.EC2) {
	t.Helper()
	o, emulator, _ := launchFleet(t, compute.Fleet{})
	return o, emulator, ec2fake.New(emulator)
}

func reserve(t *testing.T, o owners, phase compute.Phase, market compute.Market, mode compute.ReserveMode, instance string) compute.HostID {
	t.Helper()
	host := compute.NewTestHost(t, o.pool, compute.TestHost{
		Provider: compute.ProviderAWS, Phase: phase, Market: market, Region: "us-east-2", Zone: "us-east-2a", InstanceID: instance,
	})
	dbtest.Exec(t, o.pool, "update hosts set reserve_mode = $2, hibernation_configured = $3, instance_type = 'm7i.large' where id = $1",
		uuid.UUID(host), string(mode), mode == compute.ReserveHibernate)
	return host
}

func actuate(t *testing.T, o owners) compute.ActuateResult {
	t.Helper()
	result, err := o.compute.Actuate(t.Context(), discard())
	if err != nil {
		t.Fatalf("actuate: %v", err)
	}
	return result
}

func expireLeases(t *testing.T, o owners) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update hosts set launch_lease_until = now() - interval '1 second' where launch_lease_until is not null")
}

func ago(t *testing.T, o owners, host compute.HostID, column string, d time.Duration) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update hosts set "+column+" = now() - make_interval(secs => $2) where id = $1", uuid.UUID(host), d.Seconds())
}

type stopFacts struct {
	Phase     string
	Requested bool
	Forced    bool
	Refused   bool
	Stopped   bool
	Evidence  string
}

func stopOf(t *testing.T, o owners, host compute.HostID) stopFacts {
	t.Helper()
	var f stopFacts
	if err := o.pool.QueryRow(t.Context(), `
select phase, stop_requested_at is not null, force_stop_at is not null, hibernate_refused_at is not null,
       stopped_at is not null, image_evidence
from hosts where id = $1`, uuid.UUID(host)).Scan(&f.Phase, &f.Requested, &f.Forced, &f.Refused, &f.Stopped, &f.Evidence); err != nil {
		t.Fatal(err)
	}
	return f
}

func refuseAction(match func(ec2fake.Call) bool, status int, code, message string) func(ec2fake.Call) (ec2fake.Reply, bool) {
	return func(call ec2fake.Call) (ec2fake.Reply, bool) {
		return ec2fake.Error(status, code, message), match(call)
	}
}

func hibernations(call ec2fake.Call) bool {
	return call.Action == "StopInstances" && call.Form.Get("Hibernate") == "true"
}

func stopsOf(emulator *ec2fake.Emulator, instance string) []ec2fake.Call {
	var out []ec2fake.Call
	for _, c := range emulator.Calls("StopInstances") {
		if c.Form.Get("InstanceId.1") == instance {
			out = append(out, c)
		}
	}
	return out
}

func reconcile(t *testing.T, o owners) {
	t.Helper()
	if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
		t.Fatal(err)
	}
}

func TestStoppingReserveHibernatesOnceEC2AllowsAndSettlesIntoTheReserve(t *testing.T) {
	t.Parallel()
	long := time.Now().Add(-24 * time.Hour)

	t.Run("hibernated once, after EC2 allows it", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		host := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000c001")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c001", State: "running", Hibernation: true, Launched: time.Now()}, host.String())

		if r := actuate(t, o); r.Stopped != 0 || len(emulator.Calls("StopInstances")) != 0 {
			t.Fatalf("stopped %+v right after the start; EC2 refuses that", r)
		}
		ec2.Set("i-0000000000000c001", func(i *ec2fake.Instance) { i.Launched = long })
		expireLeases(t, o)
		if r := actuate(t, o); r.Stopped != 1 {
			t.Fatalf("actuate %+v, want one hibernation", r)
		}
		stops := emulator.Calls("StopInstances")
		if len(stops) != 1 || stops[0].Form.Get("Hibernate") != "true" {
			t.Fatalf("StopInstances %v, want one with Hibernate", stops)
		}
		if f := stopOf(t, o, host); f.Phase != "stopping" || !f.Requested || f.Evidence != string(compute.EvidenceUnknown) {
			t.Fatalf("after the hibernation %+v, want stopping with the stop recorded and the image unproven", f)
		}
		actuate(t, o)
		expireLeases(t, o)
		actuate(t, o)
		if n := len(emulator.Calls("StopInstances")); n != 1 {
			t.Fatalf("%d StopInstances calls, want the one", n)
		}
		ec2.Set("i-0000000000000c001", func(i *ec2fake.Instance) { i.State = "stopped" })
		expireLeases(t, o)
		actuate(t, o)
		if f := stopOf(t, o, host); f.Phase != "stopped" || !f.Stopped || f.Evidence != string(compute.EvidenceSaved) {
			t.Fatalf("after EC2 stopped it %+v, want stopped with stopped_at and the image saved", f)
		}
	})

	t.Run("a stop for another reason saved no image", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		host := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000c007")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c007", State: "stopped", Hibernation: true, StateReason: "Client.InstanceInitiatedShutdown"}, host.String())
		dbtest.Exec(t, o.pool, "update hosts set stop_requested_at = now(), image_evidence = 'unknown' where id = $1", uuid.UUID(host))
		plain := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000c008")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c008", State: "stopped", StateReason: "Client.UserInitiatedShutdown"}, plain.String())
		dbtest.Exec(t, o.pool, "update hosts set stop_requested_at = now(), image_evidence = 'unavailable' where id = $1", uuid.UUID(plain))
		unseen := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000c009")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c009", State: "stopped", Hibernation: true, StateReason: "Client.InstanceInitiatedShutdown"}, unseen.String())
		dbtest.Exec(t, o.pool, "update hosts set image_evidence = 'saved' where id = $1", uuid.UUID(unseen))
		actuate(t, o)
		for host, want := range map[compute.HostID]compute.ImageEvidence{
			host: compute.EvidenceFailed, plain: compute.EvidenceUnavailable, unseen: compute.EvidenceFailed,
		} {
			if f := stopOf(t, o, host); f.Phase != "stopped" || f.Evidence != string(want) {
				t.Errorf("host %s %+v, want stopped with image evidence %s", host, f, want)
			}
		}
	})

	t.Run("a refused hibernation is retried, then the reserve stops plainly", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		host := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000c002")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c002", State: "running", Hibernation: true, Launched: long}, host.String())
		ec2.Refuse = refuseAction(hibernations, http.StatusBadRequest, "UnsupportedOperation", "The instance is not ready to hibernate yet")

		for range 2 {
			actuate(t, o)
			if f := stopOf(t, o, host); !f.Refused || f.Requested || ec2.Get("i-0000000000000c002").State != "running" {
				t.Fatalf("after a refusal %+v, want the refusal recorded and no stop", f)
			}
			expireLeases(t, o)
		}
		ago(t, o, host, "hibernate_refused_at", 24*time.Hour)
		actuate(t, o)
		stops := emulator.Calls("StopInstances")
		if stops[len(stops)-1].Form.Get("Hibernate") != "" || ec2.Get("i-0000000000000c002").State != "stopping" {
			t.Fatalf("StopInstances %v, want the retries to end in a plain stop", stops)
		}
		if f := stopOf(t, o, host); !f.Requested || f.Evidence != string(compute.EvidenceUnavailable) {
			t.Fatalf("after the plain stop %+v, want the stop recorded without an image", f)
		}
	})

	t.Run("an instance that cannot hibernate stops plainly at once", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		refused := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000c003")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c003", State: "running", Hibernation: true, Launched: long}, refused.String())
		unconfigured := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000c004")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c004", State: "running", Launched: long}, unconfigured.String())
		ec2.Refuse = refuseAction(hibernations, http.StatusBadRequest, "UnsupportedHibernationConfiguration", "The instance was not launched with hibernation")
		if r := actuate(t, o); r.Stopped != 2 {
			t.Fatalf("actuate %+v, want both stopped in one pass", r)
		}
		if slices.ContainsFunc(stopsOf(emulator, "i-0000000000000c004"), hibernations) {
			t.Error("asked EC2 to hibernate an instance it reports without hibernation")
		}
		for _, host := range []compute.HostID{refused, unconfigured} {
			if f := stopOf(t, o, host); !f.Requested || f.Evidence != string(compute.EvidenceUnavailable) {
				t.Errorf("host %s %+v, want a plain stop recorded", host, f)
			}
		}
		for _, id := range []string{"i-0000000000000c003", "i-0000000000000c004"} {
			if s := ec2.Get(id).State; s != "stopping" {
				t.Errorf("instance %s is %s, want stopping", id, s)
			}
		}
	})

	t.Run("a stop that stays pending is forced, and a stop whose answer was lost is not repeated", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		stuck := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000c005")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c005", State: "stopping", Launched: long}, stuck.String())
		dbtest.Exec(t, o.pool, "update hosts set stop_requested_at = now() - interval '1 day', image_evidence = 'unavailable' where id = $1", uuid.UUID(stuck))
		lost := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000c006")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c006", State: "stopping", Hibernation: true, Launched: long}, lost.String())

		for range 2 {
			actuate(t, o)
			expireLeases(t, o)
		}
		stops := emulator.Calls("StopInstances")
		if len(stops) != 1 || stops[0].Form.Get("InstanceId.1") != "i-0000000000000c005" || stops[0].Form.Get("Force") != "true" {
			t.Fatalf("StopInstances %v, want one forced stop of the stuck instance and no repeat", stops)
		}
		if f := stopOf(t, o, stuck); !f.Forced || f.Evidence != string(compute.EvidenceUnavailable) {
			t.Fatalf("stuck host %+v, want the forced stop recorded", f)
		}
		if f := stopOf(t, o, lost); !f.Requested || f.Evidence != string(compute.EvidenceUnknown) {
			t.Fatalf("host with a lost answer %+v, want its hibernation recorded", f)
		}
	})
}

func TestResumeStartsTheReserveOnceAndARefusedStartKeepsIt(t *testing.T) {
	t.Parallel()

	t.Run("started once, and a refused start returns it to the reserve", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		host := reserve(t, o, compute.PhaseResuming, compute.MarketOnDemand, compute.ReserveHibernate, "i-0000000000000d001")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000d001", State: "stopped", Hibernation: true}, host.String())
		dbtest.Exec(t, o.pool, "update hosts set stop_requested_at = now(), stopped_at = now(), image_evidence = 'saved' where id = $1", uuid.UUID(host))

		if r := actuate(t, o); r.Started != 1 {
			t.Fatalf("actuate %+v, want one start", r)
		}
		if f := stopOf(t, o, host); f.Phase != "resuming" || f.Requested || f.Stopped || f.Evidence != string(compute.EvidenceSaved) {
			t.Fatalf("started host %+v, want resuming with the stop facts cleared and the image evidence kept", f)
		}
		expireLeases(t, o)
		actuate(t, o)
		if n := len(emulator.Calls("StartInstances")); n != 1 {
			t.Fatalf("%d StartInstances calls, want no repeat while EC2 starts it", n)
		}

		spot := reserve(t, o, compute.PhaseResuming, compute.MarketSpot, compute.ReserveStop, "i-0000000000000d002")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000d002", State: "stopped", SpotRequest: "sir-0000d002"}, spot.String())
		ec2.AddRequest(ec2fake.SpotRequest{ID: "sir-0000d002", State: "disabled", Instance: "i-0000000000000d002"}, spot.String())
		dbtest.Exec(t, o.pool, "update hosts set spot_request_id = 'sir-0000d002' where id = $1", uuid.UUID(spot))
		ec2.Refuse = refuseAction(func(call ec2fake.Call) bool {
			return call.Action == "StartInstances" && call.Form.Get("InstanceId.1") == "i-0000000000000d002"
		}, http.StatusInternalServerError, "InsufficientInstanceCapacity", "There is no Spot capacity available")
		actuate(t, o)
		if f := stopOf(t, o, spot); f.Phase != "stopped" {
			t.Fatalf("reserve whose start EC2 refused %+v, want stopped in the reserve", f)
		}
		cooled := dbtest.One[string](t, o.pool, `select region || '/' || availability_zone_id || '/' || instance_type || '/' || market
from capacity_cooldowns where until > now()`)
		want := dbtest.One[string](t, o.pool, `select region || '/' || coalesce(availability_zone_id, '') || '/' || instance_type || '/' || market
from hosts where id = $1`, uuid.UUID(spot))
		if cooled != want {
			t.Fatalf("cooldown %q, want the refused zone %q", cooled, want)
		}
		if n := len(emulator.Calls("TerminateInstances")); n != 0 {
			t.Fatalf("%d terminations after a refused start, want none", n)
		}
	})

	t.Run("work whose reserve was refused its start buys a host", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		host := stoppedReserve(t, o, "m7i.xlarge", "i-0000000000000d101")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000d101", State: "stopped", Type: "m7i.xlarge"}, host.String())
		dbtest.Exec(t, o.pool, `insert into capacity_cooldowns (connection_key, region, availability_zone_id, instance_type, market, until, cooled_for, reason, walk)
values ('platform', 'us-east-2', 'use2-az1', 'm7i.xlarge', 'on_demand', now() + interval '1 day', interval '1 day', 'refused', gen_random_uuid())`)
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)
		if r := planCapacity(t, o); r.Resumed != 1 {
			t.Fatalf("plan %+v, want the reserve resumed", r)
		}
		ec2.Refuse = refuseAction(func(call ec2fake.Call) bool { return call.Action == "StartInstances" },
			http.StatusInternalServerError, "InsufficientInstanceCapacity", "We currently do not have sufficient m7i.xlarge capacity")
		actuate(t, o)
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseStopped) {
			t.Fatalf("refused reserve is %s, want stopped", phase)
		}
		if r := planCapacity(t, o); r.Resumed != 0 || r.Requested != 1 {
			t.Fatalf("plan after the refused start %+v, want a host bought and no resume", r)
		}
	})

	t.Run("a Spot reserve starts only once EC2 disables its request", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		spotReserve := func(n int) compute.HostID {
			instance, request := fmt.Sprintf("i-0000000000000c04%d", n), fmt.Sprintf("sir-0000c04%d", n)
			host := reserve(t, o, compute.PhaseStopping, compute.MarketSpot, compute.ReserveStop, instance)
			ec2.Add(ec2fake.Instance{ID: instance, State: "stopped", SpotRequest: request}, host.String())
			ec2.AddRequest(ec2fake.SpotRequest{ID: request, State: "active", Instance: instance}, host.String())
			dbtest.Exec(t, o.pool, "update hosts set spot_request_id = $2, stop_requested_at = now() where id = $1", uuid.UUID(host), request)
			return host
		}
		host, waiting := spotReserve(0), spotReserve(1)

		actuate(t, o)
		for _, h := range []compute.HostID{host, waiting} {
			if f := stopOf(t, o, h); f.Phase != "stopping" || !f.Stopped {
				t.Fatalf("reserve with its Spot request still active %+v, want stopping with its instance's stop recorded", f)
			}
		}
		dbtest.Exec(t, o.pool, "update hosts set phase = 'resuming' where id = $1", uuid.UUID(waiting))
		expireLeases(t, o)
		actuate(t, o)
		for n := range 2 {
			ec2.SetRequest(fmt.Sprintf("sir-0000c04%d", n), func(r *ec2fake.SpotRequest) { r.State = "disabled" })
		}
		ec2.Refuse = refuseAction(func(call ec2fake.Call) bool { return call.Action == "DescribeSpotInstanceRequests" },
			http.StatusForbidden, "UnauthorizedOperation", "You are not authorized to perform this operation.")
		expireLeases(t, o)
		actuate(t, o)
		if phase, _ := hostPhase(t, o.pool, waiting); phase != string(compute.PhaseResuming) || len(emulator.Calls("StartInstances")) != 0 {
			t.Fatalf("reserve is %s after %d starts while its request was active and then unread, want resuming with none",
				phase, len(emulator.Calls("StartInstances")))
		}
		ec2.Refuse = nil
		expireLeases(t, o)
		if r := actuate(t, o); r.Started != 1 {
			t.Fatalf("actuate %+v once the requests read disabled, want the resumed reserve started", r)
		}
		if f := stopOf(t, o, host); f.Phase != "stopped" {
			t.Fatalf("reserve with its Spot request disabled %+v, want stopped", f)
		}
	})
}

func TestTerminatingASpotReserveEndsEveryInstanceItsRequestLaunched(t *testing.T) {
	t.Parallel()

	t.Run("a reserve's persistent request is cancelled first", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		host := reserve(t, o, compute.PhaseTerminating, compute.MarketSpot, compute.ReserveStop, "i-0000000000000d003")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000d003", State: "stopped", SpotRequest: "sir-0000d003"}, host.String())
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000d004", State: "running", SpotRequest: "sir-0000d003", Tags: map[string]string{}}, "")
		ec2.AddRequest(ec2fake.SpotRequest{ID: "sir-0000d003", State: "active", Instance: "i-0000000000000d004"}, host.String())
		dbtest.Exec(t, o.pool, "update hosts set spot_request_id = 'sir-0000d003' where id = $1", uuid.UUID(host))

		if r := actuate(t, o); r.Terminated != 1 {
			t.Fatalf("actuate %+v, want the reserve terminated", r)
		}
		for _, id := range []string{"i-0000000000000d003", "i-0000000000000d004"} {
			if s := ec2.Get(id).State; s != "shutting-down" {
				t.Errorf("instance %s is %s, want shutting down", id, s)
			}
		}
		if n := ec2.Count(); n != 2 {
			t.Fatalf("%d instances, want no relaunch after the cancel", n)
		}
	})

	t.Run("a serving host's one-time request is not", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		host := requestedAs(t, o, "m7i.large", compute.MarketSpot, "")
		if n := launch(t, o); n != 1 {
			t.Fatalf("launched %d, want 1", n)
		}
		dbtest.Exec(t, o.pool, "update hosts set phase = 'terminating' where id = $1", uuid.UUID(host))
		if r := actuate(t, o); r.Terminated != 1 {
			t.Fatalf("actuate %+v, want the host terminated", r)
		}
		instance := dbtest.One[string](t, o.pool, "select instance_id from hosts where id = $1", uuid.UUID(host))
		if s := ec2.Get(instance).State; s != "shutting-down" || len(emulator.Calls("CancelSpotInstanceRequests")) != 0 {
			t.Fatalf("instance %s after %d cancels, want shutting down with no cancel", s, len(emulator.Calls("CancelSpotInstanceRequests")))
		}
	})
}

func TestAStopThatCannotHappenRetiresTheHostInsteadOfWaiting(t *testing.T) {
	t.Parallel()

	t.Run("one-time Spot, refused and throttled stops", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		oneTime := reserve(t, o, compute.PhaseStopping, compute.MarketSpot, compute.ReserveStop, "i-0000000000000c010")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c010", State: "running", SpotRequest: "sir-0000c010"}, oneTime.String())
		refused := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000c011")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c011", State: "running"}, refused.String())
		throttled := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000c012")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c012", State: "running"}, throttled.String())
		ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
			switch {
			case call.Action != "StopInstances":
				return ec2fake.Reply{}, false
			case call.Form.Get("InstanceId.1") == "i-0000000000000c011":
				return ec2fake.Error(http.StatusBadRequest, "UnsupportedOperation", "The instance does not support stopping"), true
			default:
				return ec2fake.Error(http.StatusServiceUnavailable, "RequestLimitExceeded", "Request limit exceeded."), true
			}
		}
		actuate(t, o)
		for host, want := range map[compute.HostID]compute.Phase{
			oneTime: compute.PhaseTerminating, refused: compute.PhaseTerminating, throttled: compute.PhaseStopping,
		} {
			if phase, _ := hostPhase(t, o.pool, host); phase != string(want) {
				t.Errorf("host %s is %s, want %s", host, phase, want)
			}
		}
		if len(stopsOf(emulator, "i-0000000000000c010")) != 0 {
			t.Error("asked EC2 to stop a one-time Spot instance")
		}

		ago(t, o, throttled, "phase_at", 24*time.Hour)
		reconcile(t, o)
		if phase, _ := hostPhase(t, o.pool, throttled); phase != string(compute.PhaseTerminating) {
			t.Fatalf("host stopping for a day is %s, want terminating", phase)
		}
		expireLeases(t, o)
		actuate(t, o)
		if s := ec2.Get("i-0000000000000c012").State; s != "shutting-down" {
			t.Fatalf("its instance is %s, want shutting down", s)
		}
	})

	t.Run("a stop EC2 accepted and never finished", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		host := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000c033")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c033", State: "stopping"}, host.String())
		ago(t, o, host, "stop_requested_at", 24*time.Hour)
		ago(t, o, host, "force_stop_at", time.Minute)
		reconcile(t, o)
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseTerminating) {
			t.Fatalf("reserve still stopping a day after its first request is %s, want terminating", phase)
		}
	})

	t.Run("a refused stop cools its offer so the next pass buys elsewhere", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		used(t, o)
		host := reserve(t, o, compute.PhaseStopping, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000c021")
		dbtest.Exec(t, o.pool, "update hosts set instance_type = 'c6a.2xlarge' where id = $1", uuid.UUID(host))
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000c021", State: "running", Type: "c6a.2xlarge"}, host.String())
		ec2.Refuse = refuseAction(func(call ec2fake.Call) bool { return call.Action == "StopInstances" },
			http.StatusForbidden, "UnauthorizedOperation", "You are not authorized to perform this operation.")
		actuate(t, o)
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseTerminating) {
			t.Fatalf("host whose stop was refused is %s, want terminating", phase)
		}
		cooled := dbtest.One[bool](t, o.pool, `select exists (select 1 from capacity_cooldowns where connection_key = 'platform'
and region = 'us-east-2' and instance_type = 'c6a.2xlarge' and market = 'on_demand' and until > now())`)
		if !cooled {
			t.Fatal("the refused host's offer did not cool")
		}
		if r := plan(t, o); r.Requested == 0 {
			t.Fatalf("reserve pass %+v, want the reserve bought", r)
		}
		if n := dbtest.One[int](t, o.pool, `select count(*) from hosts where phase = 'requested' and instance_type = 'c6a.2xlarge'
and region = 'us-east-2' and market = 'on_demand'`); n != 0 {
			t.Fatalf("bought %d more of the refused offer", n)
		}
	})
}

func TestAtLossSpendIsCountedFromBilledPhaseHistory(t *testing.T) {
	t.Parallel()
	o, _, _ := reserveFleet(t)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseReady, Market: compute.MarketOnDemand,
		Region: "us-east-2", Zone: "us-east-2a", InstanceID: "i-0000000000000c032"})
	dbtest.Exec(t, o.pool, `update hosts set margin_waived = true, hourly_micros = 3600000 where id = $1`, uuid.UUID(host))
	dbtest.Exec(t, o.pool, `update host_phase_changes set at = now() - interval '1 day' where host_id = $1`, uuid.UUID(host))
	today := func() float64 {
		return dbtest.One[float64](t, o.pool, `select extract(epoch from now() - date_trunc('day', now() at time zone 'utc') at time zone 'utc')::float8`)
	}
	for {
		before := today()
		spent, err := compute.New(o.pool).AtLossSpentToday(t.Context(), compute.BilledPhases())
		if err != nil {
			t.Fatal(err)
		}
		after := today()
		if after < before {
			continue
		}
		if low, high := int64(before*1000)-1, int64(after*1000)+1; spent < low || spent > high {
			t.Fatalf("spent %d micros, want the %d to %d that $3.60 an hour costs since midnight UTC", spent, low, high)
		}
		return
	}
}

func TestReconcileLeavesAHostThatMovedSinceItsSnapshot(t *testing.T) {
	t.Parallel()

	t.Run("a reserve that moved on", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		stopping := reserve(t, o, compute.PhasePreparing, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000e010")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e010", State: "running"}, stopping.String())
		joined := reserve(t, o, compute.PhaseResuming, compute.MarketOnDemand, compute.ReserveStop, "i-0000000000000e011")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000e011", State: "running"}, joined.String())
		ago(t, o, joined, "phase_at", 24*time.Hour)
		moved := false
		ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
			if call.Action == "DescribeInstances" && !moved {
				moved = true
				dbtest.Exec(t, o.pool, "update hosts set phase = 'stopping', phase_at = now(), stop_requested_at = now() where id = $1", uuid.UUID(stopping))
				dbtest.Exec(t, o.pool, "update hosts set phase = 'joining', phase_at = now() where id = $1", uuid.UUID(joined))
				ec2.Instances["i-0000000000000e010"].State = "stopping"
			}
			return ec2fake.Reply{}, false
		}
		reconcile(t, o)
		for host, want := range map[compute.HostID]compute.Phase{stopping: compute.PhaseStopping, joined: compute.PhaseJoining} {
			if phase, _ := hostPhase(t, o.pool, host); phase != string(want) {
				t.Errorf("host %s is %s, want %s", host, phase, want)
			}
		}
		for id, want := range map[string]string{"i-0000000000000e010": "stopping", "i-0000000000000e011": "running"} {
			if s := ec2.Get(id).State; s != want {
				t.Errorf("instance %s is %s, want %s", id, s, want)
			}
		}
	})

	t.Run("a launch recorded while EC2 was listed", func(t *testing.T) {
		t.Parallel()
		o, emulator, _ := launchFleet(t, compute.Fleet{})
		host := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseRequested, Region: "us-east-2"})
		const instance = "i-0000000000000b101"
		emulator.On("DescribeInstances", func(call ec2fake.Call) ec2fake.Reply {
			if !strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
				return ec2fake.DescribeInstancesReply()
			}
			if _, err := o.pool.Exec(t.Context(), "update hosts set phase = 'provisioning', instance_id = $2, launched_at = now() where id = $1",
				uuid.UUID(host), instance); err != nil {
				t.Error(err)
			}
			return ec2fake.DescribeInstancesReply(ec2fake.ListedInstance{ID: instance, State: "pending",
				Tags: map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": host.String()}})
		})
		emulator.On("TerminateInstances", terminateInstancesReply)
		reconcile(t, o)
		if got := terminated(emulator); len(got) > 0 {
			t.Fatalf("terminated %v, the instance its host recorded", got)
		}
	})
}

func TestOneActuatorTerminatesEachInstanceOnce(t *testing.T) {
	t.Parallel()
	o, emulator, ec2 := reserveFleet(t)
	var instances []string
	for n := range 4 {
		id := fmt.Sprintf("i-00000000000007%03d", n)
		host := compute.NewTestHost(t, o.pool, compute.TestHost{
			Provider: compute.ProviderAWS, Phase: compute.PhaseDraining, Market: compute.MarketOnDemand,
			Region: "us-east-2", Zone: "us-east-2a", InstanceID: id,
		})
		ec2.Add(ec2fake.Instance{ID: id, State: "running"}, host.String())
		instances = append(instances, id)
	}
	for n := range 2 {
		id := fmt.Sprintf("i-00000000000008%03d", n)
		host := reserve(t, o, compute.PhaseStopped, compute.MarketOnDemand, compute.ReserveStop, id)
		dbtest.Exec(t, o.pool, "update hosts set phase = 'terminating', state = 'retired' where id = $1", uuid.UUID(host))
		ec2.Add(ec2fake.Instance{ID: id, State: "stopped"}, host.String())
		instances = append(instances, id)
	}
	// EC2's reads are eventually consistent: each instance is listed in the
	// state from before its terminate for the next staleReads listings.
	const staleReads = 3
	stale := map[string]int{}
	var unleased []string
	ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
		switch call.Action {
		case "TerminateInstances":
			for _, id := range ec2fake.List(call.Form, "InstanceId") {
				stale[id] = staleReads
				var leased bool
				if err := o.pool.QueryRow(t.Context(),
					"select coalesce(launch_lease_until > now(), false) from hosts where instance_id = $1", id).Scan(&leased); err != nil || !leased {
					unleased = append(unleased, id)
				}
			}
		case "DescribeInstances":
			now := map[string]string{}
			for id, i := range ec2.Instances {
				if stale[id] > 0 && i.Was != "" {
					stale[id]--
					now[id], i.State = i.State, i.Was
				}
			}
			reply := ec2.DescribeInstances(call)
			for id, state := range now {
				ec2.Instances[id].State = state
			}
			return reply, true
		}
		return ec2fake.Reply{}, false
	}
	ended := func() bool {
		return dbtest.One[int](t, o.pool, "select count(*)::int from hosts where instance_id = any($1) and phase in ('deleted', 'failed')", instances) == len(instances)
	}
	for round := 1; !ended(); round++ {
		if round > 4*staleReads {
			t.Fatalf("hosts not ended after %d rounds of passes", round-1)
		}
		expireLeases(t, o)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				<-start
				if _, err := o.compute.Actuate(t.Context(), discard()); err != nil {
					t.Errorf("actuate: %v", err)
				}
				if err := o.compute.Retire(t.Context(), discard()); err != nil {
					t.Errorf("retire: %v", err)
				}
			})
		}
		wg.Go(func() {
			<-start
			if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
				t.Errorf("reconcile: %v", err)
			}
		})
		close(start)
		wg.Wait()
	}
	calls := map[string]int{}
	for _, c := range emulator.Calls("TerminateInstances") {
		for _, id := range ec2fake.List(c.Form, "InstanceId") {
			calls[id]++
		}
	}
	for _, id := range instances {
		if calls[id] != 1 {
			t.Errorf("instance %s: %d TerminateInstances calls, want 1", id, calls[id])
		}
	}
	if len(unleased) > 0 {
		t.Errorf("terminated %v without the row's lease", unleased)
	}
}
