package compute_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestFleetSpendCountsThePlatformsOwnHostsOverTheirHistory(t *testing.T) {
	t.Parallel()
	o, _, _ := reserveFleet(t)
	running := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketOnDemand,
		Region: "us-east-2", Zone: "us-east-2a", InstanceID: "i-0000000000000f001"})
	dbtest.Exec(t, o.pool, `update hosts set instance_type = 'm7i.large', hourly_micros = 3600000 where id = $1`, uuid.UUID(running))
	dbtest.Exec(t, o.pool, `update host_phase_changes set at = now() - interval '2 hours' where host_id = $1`, uuid.UUID(running))

	stopped := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Phase: compute.PhaseStopped, Market: compute.MarketSpot,
		Region: "us-east-2", Zone: "us-east-2a", InstanceID: "i-0000000000000f002"})
	dbtest.Exec(t, o.pool, `update hosts set instance_type = 'c6a.2xlarge', hourly_micros = 900000 where id = $1`, uuid.UUID(stopped))
	dbtest.Exec(t, o.pool, `update host_phase_changes set at = now() - interval '40 days' where host_id = $1`, uuid.UUID(stopped))
	dbtest.Exec(t, o.pool, `insert into host_phase_changes (host_id, at, phase, capacity_state)
values ($1, now() - interval '35 days', 'stopped', 'draining')`, uuid.UUID(stopped))

	for _, kind := range []compute.HostKind{compute.KindConnection, compute.KindMachine} {
		other := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: kind, Provider: compute.ProviderAWS, Market: compute.MarketOnDemand,
			Region: "us-east-2", Zone: "us-east-2a", InstanceID: "i-other-" + string(kind)})
		dbtest.Exec(t, o.pool, `update hosts set instance_type = 'm7i.large', hourly_micros = 50000000 where id = $1`, uuid.UUID(other))
	}

	if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
		t.Fatal(err)
	}
	ranSeconds := func() float64 {
		return dbtest.One[float64](t, o.pool, `
select extract(epoch from clock_timestamp() - min(at))::float8 from host_phase_changes where host_id = $1`, uuid.UUID(running))
	}
	before := ranSeconds()
	spend, err := o.compute.FleetSpend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	after := ranSeconds()
	if spend.Running != (compute.SpendShare{Hosts: 1, HourlyMicros: 3_600_000}) {
		t.Fatalf("running %+v, want the one platform host at $3.60 an hour", spend.Running)
	}
	if spend.Stopped.Hosts != 1 || spend.Stopped.HourlyMicros <= 0 || spend.Stopped.HourlyMicros >= 900_000 {
		t.Fatalf("stopped %+v, want the reserve at its volumes, less than its running price", spend.Stopped)
	}
	const runningMicrosPerSecond = 3_600_000 / 3600
	stoppedDay, clockSkew := 24*spend.Stopped.HourlyMicros, 1+spend.Stopped.HourlyMicros*10/3600
	low, high := stoppedDay+int64(before*runningMicrosPerSecond)-clockSkew, stoppedDay+int64(after*runningMicrosPerSecond)+clockSkew
	if spend.WindowMicros < low || spend.WindowMicros > high {
		t.Fatalf("last 24 hours cost %d micros, want %d to %d: the time the host has run and 24 h stopped", spend.WindowMicros, low, high)
	}
}
