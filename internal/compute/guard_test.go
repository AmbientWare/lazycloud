package compute_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestThePlatformStopsWhenItsWindowsCostReachesTheLimit(t *testing.T) {
	t.Parallel()
	o, _, _ := reserveFleet(t)
	dbtest.Exec(t, o.pool, "insert into admin_alerts (email) values ('ops@example.com')")
	host := cloudHost(t, o, compute.MarketOnDemand, "i-0000000000000d001")
	dbtest.Exec(t, o.pool, "update hosts set instance_type = 'm7i.large', hourly_micros = 10000000 where id = $1", uuid.UUID(host))
	dbtest.Exec(t, o.pool, "update host_phase_changes set at = now() - interval '40 hours' where host_id = $1", uuid.UUID(host))

	minute := func(fromNow time.Duration) int {
		at := time.Now().Add(fromNow).UTC()
		return at.Hour()*60 + at.Minute()
	}
	cost := func(dollars int64) *int64 { return new(dollars * 1_000_000) }
	set := func(s apitypes.FleetGuardSettings) {
		t.Helper()
		if err := o.compute.SetFleetGuard(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, stopped bool) {
		t.Helper()
		got, err := o.compute.GuardFleet(t.Context())
		if err != nil || got != stopped {
			t.Fatalf("%s: stopped %v, %v; want %v", when, got, err, stopped)
		}
	}
	open := apitypes.FleetGuardSettings{Enabled: true, LimitMicros: cost(15), StartMinuteUtc: minute(-3 * time.Hour), EndMinuteUtc: minute(3 * time.Hour)}

	set(open)
	want("just turned on, with the cost before it", false)
	dbtest.Exec(t, o.pool, "update fleet_guard set counted_from = now() - interval '30 days'")
	for _, c := range []struct {
		when    string
		change  func(*apitypes.FleetGuardSettings)
		stopped bool
	}{
		{"turned off", func(s *apitypes.FleetGuardSettings) { s.Enabled = false }, false},
		{"outside its hours", func(s *apitypes.FleetGuardSettings) {
			s.StartMinuteUtc, s.EndMinuteUtc = minute(3*time.Hour), minute(6*time.Hour)
		}, false},
		{"under its limit, though the day is over it", func(s *apitypes.FleetGuardSettings) { s.LimitMicros = cost(60) }, false},
		{"over its limit", func(*apitypes.FleetGuardSettings) {}, true},
		{"turned off once stopped", func(s *apitypes.FleetGuardSettings) { s.Enabled = false }, true},
	} {
		s := open
		c.change(&s)
		set(s)
		dbtest.Exec(t, o.pool, "update fleet_guard set counted_from = now() - interval '30 days'")
		want(c.when, c.stopped)
	}
	if sent := dbtest.One[int](t, o.pool, "select count(*)::int from email_outbox where recipient = 'ops@example.com'"); sent != 1 {
		t.Fatalf("%d emails sent for one stop, want 1", sent)
	}

	set(open)
	if err := o.compute.ResumeFleet(t.Context()); err != nil {
		t.Fatal(err)
	}
	want("resumed within the window that stopped it", false)
}

func TestAStoppedPlatformLetsItsHostsGoAndBuysOnlyForDatabases(t *testing.T) {
	t.Parallel()
	o, _, ec2 := reserveFleet(t)
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	idle, kept := "i-0000000000000d011", "i-0000000000000d012"
	for _, id := range []string{idle, kept} {
		ec2.Add(ec2fake.Instance{ID: id, State: "running"}, "")
	}
	cloudHost(t, o, compute.MarketSpot, idle)
	reserved := reserve(t, o, compute.PhaseStopped, compute.MarketOnDemand, compute.ReserveStop, kept)
	pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, 1<<30)
	database := newDatabase(t, o, dev, billing.DatabaseSizes()[0].Name, "us-east-2", "us-east-2a").pending(t, o, dev)
	if err := o.compute.StopFleet(t.Context()); err != nil {
		t.Fatal(err)
	}

	r := planCapacity(t, o)
	if r.Requested != 1 || r.Resumed != 0 || r.Drained != 1 || r.Retired != 1 || !boughtFor(t, o, database).pool {
		t.Fatalf("plan %+v, want the idle host drained, reserve %s retired and only the database's host started", r, reserved)
	}

	if err := o.compute.ResumeFleet(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r := planCapacity(t, o); r.Requested+r.Resumed == 0 {
		t.Fatalf("plan %+v after resuming, want a host for the pending container", r)
	}
}
