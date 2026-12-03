package compute_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/images"
)

func fleetHost(t *testing.T, o owners, phase compute.Phase, typ, instance string) compute.HostID {
	t.Helper()
	ct, ok := compute.CatalogTypeNamed(typ)
	if !ok {
		t.Fatalf("no catalog type %s", typ)
	}
	usable := ct.Usable(0)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{
		Provider: compute.ProviderAWS, Phase: phase, Market: compute.MarketOnDemand, Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1",
		InstanceID: instance, CPU: int64(usable.CPUMillis), Memory: usable.MemoryBytes,
	})
	price, _ := ct.OnDemandMicros("us-east-2")
	dbtest.Exec(t, o.pool, "update hosts set instance_type = $2, hourly_micros = $3 where id = $1",
		uuid.UUID(host), typ, price)
	return host
}

func stoppedReserve(t *testing.T, o owners, typ, instance string) compute.HostID {
	t.Helper()
	host := fleetHost(t, o, compute.PhaseStopped, typ, instance)
	dbtest.Exec(t, o.pool, `update hosts set state = 'offline', reserve_mode = 'stop', prepared_agent_version = '1.0.0', image_evidence = 'unavailable',
	                stopped_at = now() - interval '10 minutes' where id = $1`, uuid.UUID(host))
	return host
}

func keepWindowPassed(t *testing.T, o owners, market string) {
	t.Helper()
	dbtest.Exec(t, o.pool, `update fleet_markets set plan = jsonb_set(plan, '{holds,running,at}', to_jsonb(now() - make_interval(secs => $2)))
where market = $1`, market, (3 * compute.DefaultPolicy().Keep).Seconds())
}

func idleHost(t *testing.T, o owners, typ, instance string) compute.HostID {
	t.Helper()
	host := fleetHost(t, o, compute.PhaseReady, typ, instance)
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '1 hour' where id = $1", uuid.UUID(host))
	return host
}

func TestAPassCountsLoadWhereItRuns(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{Regions: []string{}}))
	host := fleetHost(t, o, compute.PhaseReady, "c6a.4xlarge", "i-0000000000000a001")
	alice := newUser(t, o.pool, "alice@example.com")
	ws := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, ws, `{}`)
	for _, c := range []struct {
		class string
		cpu   int64
	}{{"auto", 1000}, {"pinned", 500}, {"non_preemptible", 2000}} {
		dbtest.Exec(t, o.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, rate_class, assigned_at, ready_at)
values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, $4, 1 << 30, $5, now(), now())`, ws, release, uuid.UUID(host), c.cpu, c.class)
	}
	gpuHost := fleetHost(t, o, compute.PhaseReady, "g6.xlarge", "i-0000000000000a002")
	dbtest.Exec(t, o.pool, "update hosts set gpu_type = 'L4', gpu_count = 1 where id = $1", uuid.UUID(gpuHost))
	gpuRelease := newRelease(t, o.pool, ws, `{"resources": {"gpu": ["L4"], "gpu_count": 1}}`)
	dbtest.Exec(t, o.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, gpu_count, rate_class, assigned_at, ready_at)
values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1 << 30, 1, 'auto', now(), now())`, ws, gpuRelease, uuid.UUID(gpuHost))
	dbtest.Exec(t, o.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, rate_class, assigned_at, ready_at)
values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 250, 1 << 30, 'auto', now(), now())`, ws, release, uuid.UUID(gpuHost))
	if _, err := o.compute.Plan(t.Context(), discard()); err != nil {
		t.Fatal(err)
	}
	markets, err := o.compute.PublishedPlan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	load := map[bool]cpu.Millis{}
	cards := map[bool]int{}
	for _, m := range markets {
		switch m.GPUType {
		case "":
			load[m.Preemptible] = m.Load.CPUMillis
		case "L4":
			cards[m.Preemptible] = m.Load.GPUs
		}
	}
	if load[true] != 250 || load[false] != 3500 {
		t.Fatalf("Spot load %v and on-demand %v, want the 250 packed and the 3500 on the on-demand host", load[true], load[false])
	}
	if cards[true] != 0 || cards[false] != 1 {
		t.Fatalf("L4 Spot load %d cards and on-demand %d, want the card on the on-demand host", cards[true], cards[false])
	}
}

func TestSpotHeadroomFollowsASteadyArrivalRateAndTheLargestBurst(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		created string
		want    cpu.Millis
	}{
		{"steady", "now() - make_interval(secs => 20 * (n / 4))", 13_000},
		{"burst", "to_timestamp(floor(extract(epoch from now()) / 5) * 5 - 0.8 + n * 0.1)", 16_000},
	} {
		o := newOwners(t, fleetConfig(compute.Fleet{Regions: []string{}}))
		host := fleetHost(t, o, compute.PhaseReady, "c6a.8xlarge", "i-0000000000000b001")
		dbtest.Exec(t, o.pool, "update hosts set market = 'spot' where id = $1", uuid.UUID(host))
		alice := newUser(t, o.pool, "alice@example.com")
		ws := newWorkspace(t, o.pool, "dev", alice)
		release := newRelease(t, o.pool, ws, `{}`)
		dbtest.Exec(t, o.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at, created_at)
select $1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1 << 30, now(), now(), `+c.created+`
from generate_series(0, 15) n`, ws, release, uuid.UUID(host))
		if _, err := o.compute.Plan(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		markets, err := o.compute.PublishedPlan(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range markets {
			if m.Preemptible && m.GPUType == "" && m.WarmTarget.CPUMillis != c.want {
				t.Errorf("%s: Spot warm target %v, want %v", c.name, m.WarmTarget.CPUMillis, c.want)
			}
		}
	}
}

func staleMarkets(t *testing.T, o owners) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update fleet_markets set generated_at = now() - interval '61 seconds'")
}

type hostRow struct {
	Phase       string
	ReserveMode *string
}

func hostRowOf(t *testing.T, o owners, host compute.HostID) hostRow {
	t.Helper()
	var r hostRow
	if err := o.pool.QueryRow(t.Context(), `
select phase, reserve_mode from hosts where id = $1`, uuid.UUID(host)).Scan(&r.Phase, &r.ReserveMode); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPendingWorkResumesAReadyReserveBeforeBuying(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	publish(t, o.compute)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	reserve := stoppedReserve(t, o, "m7i.xlarge", "i-0000000000000f001")
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)

	if r := planCapacity(t, o); r.Resumed != 1 || r.Requested != 0 {
		t.Fatalf("plan %+v, want the reserve resumed and nothing bought", r)
	}
	if h := hostRowOf(t, o, reserve); h.Phase != string(compute.PhaseResuming) || h.ReserveMode != nil {
		t.Fatalf("reserve %+v, want a requested resume to serve", h)
	}
	if w := capacityWait(t, o, container); w != string(compute.WaitProvisioning) {
		t.Fatalf("container waits %q, want provisioning", w)
	}
	if got := dbtest.One[uuid.UUID](t, o.pool, "select capacity_host_id from containers where id = $1", container); got != uuid.UUID(reserve) {
		t.Fatalf("container waits for %s, want the resumed reserve", got)
	}
	if r := planCapacity(t, o); r.Resumed != 0 || r.Requested != 0 {
		t.Fatalf("pass after the resume %+v, want the container waiting for the reserve", r)
	}
}

func TestSpotWorkResumesAnOnDemandReserveOnlyWhileSpotCannotHostItAboveTheTarget(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		reserves int
		spot     bool
		borrows  bool
	}{{2, false, false}, {3, false, true}, {3, true, false}} {
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		publish(t, o.compute)
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		var reserves []uuid.UUID
		for n := range c.reserves {
			reserves = append(reserves, uuid.UUID(stoppedReserve(t, o, "c6a.4xlarge", "i-000000000000f1"+string(rune('0'+n))+"0")))
		}
		container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, gib)
		if c.spot {
			spotPrices(t, o)
		}
		plan(t, o)
		host := dbtest.One[*uuid.UUID](t, o.pool, "select capacity_host_id from containers where id = $1", container)
		if borrowed := host != nil && slices.Contains(reserves, *host); borrowed != c.borrows {
			t.Errorf("with %d on-demand reserves and Spot quoted %v: the Spot container waits for %v, borrowed %v", c.reserves, c.spot, host, borrowed)
		}
	}
}

func TestPendingLaunchesNeverJustifyRetiringServingHosts(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	publish(t, o.compute)
	serving := idleHost(t, o, "m7i.2xlarge", "i-0000000000000f201")
	fleetHost(t, o, compute.PhaseRequested, "m7i.2xlarge", "")

	plan(t, o)
	if h := hostRowOf(t, o, serving); h.Phase != string(compute.PhaseReady) {
		t.Fatalf("serving host is %s while the only other host is launching, want ready", h.Phase)
	}
}

func TestAnIdleHostReturnsToTheReserveWhileTheReserveIsShort(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	publish(t, o.compute)
	a := idleHost(t, o, "m7i.2xlarge", "i-0000000000000f301")
	b := idleHost(t, o, "m7i.2xlarge", "i-0000000000000f302")
	dbtest.Exec(t, o.pool, "update hosts set hibernation_configured = true where id = any($1)", []uuid.UUID{uuid.UUID(a), uuid.UUID(b)})
	next := dbtest.Listen(t, o.pool, database.ChannelHost)

	if r := plan(t, o); r.Returned != 1 || r.Drained != 0 {
		t.Fatalf("plan %+v, want one host returned to the reserve", r)
	}
	returned, kept := a, b
	if hostRowOf(t, o, a).Phase == string(compute.PhaseReady) {
		returned, kept = b, a
	}
	if h := hostRowOf(t, o, returned); h.Phase != string(compute.PhasePreparing) || h.ReserveMode == nil || *h.ReserveMode != "hibernate" {
		t.Fatalf("returned host %+v, want preparing to hibernate", h)
	}
	if h := hostRowOf(t, o, kept); h.Phase != string(compute.PhaseReady) {
		t.Fatalf("the warm target's host is %s, want ready", h.Phase)
	}
	if n := next(); n.Payload != returned.String() {
		t.Fatalf("host notification %+v, want one naming the returned host", n)
	}
}

func TestGrowthStopsAtSixteenActionsPerMarketAndPass(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{MaxHosts: 30}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
	for range 20 {
		pendingContainer(t, o.pool, dev, release, 20_000, 64*gib)
	}
	if r := planCapacity(t, o); r.Requested != 16 {
		t.Fatalf("first pass %+v, want 16 hosts", r)
	}
	if r := planCapacity(t, o); r.Requested != 4 {
		t.Fatalf("second pass %+v, want the 4 left", r)
	}
}

func TestAReserveWhoseAgentNeverAnswersFails(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	stuck := fleetHost(t, o, compute.PhasePreparing, "m7i.large", "i-0000000000000f601")
	updating := fleetHost(t, o, compute.PhasePreparing, "m7i.large", "i-0000000000000f602")
	recent := fleetHost(t, o, compute.PhasePreparing, "m7i.large", "i-0000000000000f603")
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '16 minutes', reserve_mode = 'stop' where id = any($1)",
		[]uuid.UUID{uuid.UUID(stuck), uuid.UUID(updating)})
	dbtest.Exec(t, o.pool, "update hosts set updating_until = now() + interval '1 minute' where id = $1", uuid.UUID(updating))
	dbtest.Exec(t, o.pool, "update hosts set reserve_mode = 'stop' where id = $1", uuid.UUID(recent))

	if r := planCapacity(t, o); r.Failed != 1 {
		t.Fatalf("plan %+v, want one reserve failed", r)
	}
	for host, want := range map[compute.HostID]compute.Phase{
		stuck: compute.PhaseTerminating, updating: compute.PhasePreparing, recent: compute.PhasePreparing,
	} {
		phase, failure := hostPhase(t, o.pool, host)
		if phase != string(want) || (want == compute.PhaseTerminating && (failure == nil || *failure != string(compute.FailureServiceLost))) {
			t.Errorf("host %s is %s (%v), want %s", host, phase, failure, want)
		}
	}
	if !offerCooled(t, o, "m7i.large") {
		t.Fatal("the failed reserve's offer did not cool, so the pass could buy it again")
	}
}

func offerCooled(t *testing.T, o owners, typ string) bool {
	t.Helper()
	return dbtest.One[bool](t, o.pool, `select exists (select 1 from capacity_cooldowns where connection_key = 'platform'
and region = 'us-east-2' and instance_type = $1 and market = 'on_demand' and until > now())`, typ)
}

func TestARefusedReserveDrainsAndCoolsItsOffer(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	publish(t, o.compute)
	refused := idleHost(t, o, "m7i.2xlarge", "i-0000000000000fc01")
	other := idleHost(t, o, "c6a.2xlarge", "i-0000000000000fc02")
	dbtest.Exec(t, o.pool, "update hosts set hibernation_configured = true where id = any($1)", []uuid.UUID{uuid.UUID(refused), uuid.UUID(other)})
	dbtest.Exec(t, o.pool, "update hosts set reserve_mode = 'hibernate', phase_at = now() where id = $1", uuid.UUID(refused))

	if r := plan(t, o); r.Drained != 1 || r.Returned != 0 {
		t.Fatalf("plan %+v, want the refused host drained, not asked again", r)
	}
	if phase, _ := hostPhase(t, o.pool, refused); phase != string(compute.PhaseDraining) {
		t.Fatalf("refused host is %s, want draining", phase)
	}
	if !offerCooled(t, o, "m7i.2xlarge") {
		t.Fatal("the refused host's offer did not cool")
	}
	if n := dbtest.One[int](t, o.pool, `select count(*) from hosts where phase = 'requested' and instance_type = 'm7i.2xlarge'
and region = 'us-east-2' and market = 'on_demand'`); n != 0 {
		t.Fatalf("bought %d more of the refused host's offer", n)
	}
}

func TestReservesBeingPreparedHoldHostRoom(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{MaxHosts: 2}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	fleetHost(t, o, compute.PhaseReady, "m7i.2xlarge", "i-0000000000000fd01")
	preparing := fleetHost(t, o, compute.PhasePreparing, "m7i.2xlarge", "i-0000000000000fd02")
	dbtest.Exec(t, o.pool, "update hosts set reserve_mode = 'stop' where id = $1", uuid.UUID(preparing))
	pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 40_000, 64*gib)

	if r := planCapacity(t, o); r.Requested != 0 || r.Limited != 1 {
		t.Fatalf("plan %+v, want the container held by the fleet limit", r)
	}
}

func TestQuotaUseIsTheSnapshotsHosts(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	dbtest.Exec(t, o.pool, `insert into fleet_quotas (owner, region, quota_class, market, vcpus, observed_at) values ('platform', 'us-east-2', 'standard', 'on_demand', 8, now())`)
	stuck := fleetHost(t, o, compute.PhasePreparing, "m7i.2xlarge", "i-0000000000000fe01")
	dbtest.Exec(t, o.pool, "update hosts set reserve_mode = 'stop', phase_at = now() - interval '16 minutes' where id = $1", uuid.UUID(stuck))
	pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)

	if r := planCapacity(t, o); r.Failed != 1 || r.Requested != 1 {
		t.Fatalf("plan %+v, want the stuck reserve failed and one host bought", r)
	}
	if got := requested(t, o); len(got) != 1 || !strings.Contains(got[0], "on_demand us-east-2") {
		t.Fatalf("requested %v, want us-east-2, whose quota the failed reserve no longer holds", got)
	}
}

func TestQuotaRoomsAndSpotPricesSteerPurchases(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, gib)
	dbtest.Exec(t, o.pool, `insert into fleet_quotas (owner, region, quota_class, market, vcpus, observed_at) values ('platform', 'us-east-2', 'standard', 'spot', 0, now())`)

	if r := planCapacity(t, o); r.Requested != 1 {
		t.Fatalf("plan %+v, want one host", r)
	}
	if got := requested(t, o); len(got) != 1 || !strings.Contains(got[0], "spot us-west-1") {
		t.Fatalf("requested %v, want Spot in us-west-1 while us-east-2 has no Spot quota", got)
	}
}

func TestThePassPublishesEachMarketAndLogsOnlyChangedDecisions(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{Regions: []string{}}))
	used(t, o)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	pass := func() time.Time {
		t.Helper()
		if _, err := o.compute.Plan(t.Context(), logger); err != nil {
			t.Fatal(err)
		}
		return dbtest.One[time.Time](t, o.pool, "select max(generated_at) from fleet_markets")
	}
	first := pass()
	if n := strings.Count(logs.String(), "fleet market plan"); n != 8 {
		t.Fatalf("%d decision lines, want one per market:\n%s", n, logs.String())
	}
	markets, err := o.compute.PublishedPlan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(markets) != 8 {
		t.Fatalf("%d published markets, want CPU and three cards, each on Spot and on-demand", len(markets))
	}
	for _, m := range markets {
		if d := m.ExpiresAt.Sub(m.GeneratedAt); d != 5*time.Minute {
			t.Errorf("market %+v expires %s after it was generated", m, d)
		}
		if m.GPUType == "" && (m.WarmTarget.CPUMillis != 1000 || m.Reason != compute.WaitNoOffer) {
			t.Errorf("CPU market %+v, want the 1 CPU warm floor short for want of an offer", m)
		}
	}
	logs.Reset()
	if again := pass(); !again.Equal(first) || logs.Len() > 0 {
		t.Fatalf("a pass that acted on nothing published again at %s:\n%s", again, logs.String())
	}
	staleMarkets(t, o)
	if refreshed := pass(); !refreshed.After(first) || strings.Contains(logs.String(), "fleet market plan") {
		t.Fatalf("a minute-old plan refreshed at %s, logging:\n%s", refreshed, logs.String())
	}
	var raw []byte
	if err := o.pool.QueryRow(t.Context(), "select plan from fleet_markets where market = 'spot:cpu'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var published map[string]any
	if err := json.Unmarshal(raw, &published); err != nil || published["decision"] == "" {
		t.Fatalf("published plan %s %v, want a decision", raw, err)
	}
}

func TestTargetsFollowRunningAndPendingLoad(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{Regions: []string{}}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketSpot, Region: "us-east-2", CPU: 16_000, Memory: 64 * gib})
	release := newRelease(t, o.pool, dev, `{}`)
	dbtest.Exec(t, o.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
select $1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 4000, 4::bigint << 30, now(), now() from generate_series(1, 4)`, dev, release, uuid.UUID(host))
	for range 8 {
		pendingContainer(t, o.pool, dev, release, 4000, 4*gib)
	}
	plan(t, o)
	if spot := publishedMarket(t, o, true); spot.Load.CPUMillis != 48_000 || spot.WarmTarget.CPUMillis != 16_000 ||
		spot.StoppedTarget.CPUMillis != 3000+8000 {
		t.Fatalf("Spot market %+v, want warm room for the 16 CPU batch that ran, above 25%% of 48 CPU, and the stopped floors", spot)
	}
	if od := publishedMarket(t, o, false); od.WarmTarget.CPUMillis != 1000 || od.StoppedTarget.CPUMillis != 3000+8000 {
		t.Fatalf("on-demand market %+v, want its floors", od)
	}
	dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now()")
	staleMarkets(t, o)
	plan(t, o)
	if spot := publishedMarket(t, o, true); spot.Load.CPUMillis != 0 || spot.Holds.Running.Load.CPUMillis < 48_000 {
		t.Fatalf("Spot market once its work stopped %+v, want no load and a running target still holding the 48 CPU burst", spot)
	}
}

func TestAPendingContainerResumesAReserveThatJoinsAndTakesIt(t *testing.T) {
	t.Parallel()
	o, _, ec2 := reserveFleet(t)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	host := stoppedReserve(t, o, "m7i.xlarge", "i-0000000000000f801")
	ec2.add(fakeInstance{ID: "i-0000000000000f801", State: "stopped", Type: "m7i.xlarge"}, host.String())
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)

	if r := planCapacity(t, o); r.Resumed != 1 {
		t.Fatalf("plan %+v, want the reserve resumed", r)
	}
	if r := actuate(t, o); r.Started != 1 {
		t.Fatalf("actuate %+v, want the reserve started", r)
	}
	usable, _ := compute.CatalogTypeNamed("m7i.xlarge")
	if _, err := o.compute.OpenSession(t.Context(), host, compute.SessionOpen{
		BootID: "boot-2", AgentVersion: "1.0.0",
		Capacity: compute.Capacity{CPUMillis: usable.Usable(0).CPUMillis, MemoryBytes: usable.Usable(0).MemoryBytes},
	}); err != nil {
		t.Fatal(err)
	}
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseReady) {
		t.Fatalf("resumed host is %s after its Hello, want ready", phase)
	}
	if n := place(t, o); n != 1 {
		t.Fatalf("placed %d, want the container", n)
	}
	if got := containerHost(t, o.pool, container); got == nil || *got != uuid.UUID(host) {
		t.Fatalf("container on %v, want the resumed reserve", got)
	}
}

func TestAnAccountNoWorkspaceUsesKeepsNoHosts(t *testing.T) {
	t.Parallel()
	o, _, customer := connectionFleet(t)
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)
	dev := newWorkspace(t, o.pool, "dev", alice)
	dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, dev)
	recent := idleHost(t, o, "m7i.large", "i-0000000000000f903")
	dbtest.Exec(t, o.pool, "update hosts set kind = 'connection', connection_id = $1 where id = $2", conn.ID, uuid.UUID(recent))
	work := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)
	placeOn(t, o, work, recent)
	planCapacity(t, o)

	dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", work)
	dbtest.Exec(t, o.pool, "update workspaces set state = 'deleting', deletion_requested_at = now() where id = $1", dev)
	planCapacity(t, o)
	if phase, _ := hostPhase(t, o.pool, recent); phase != string(compute.PhaseDraining) {
		t.Fatalf("connection host after its workspace was deleted is %s, want draining", phase)
	}
}

func publishedMarket(t *testing.T, o owners, preemptible bool) compute.PublishedMarket {
	t.Helper()
	markets, err := o.compute.PublishedPlan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range markets {
		if m.Preemptible == preemptible && m.GPUType == "" {
			return m
		}
	}
	t.Fatalf("no published CPU market preemptible=%t", preemptible)
	return compute.PublishedMarket{}
}

func TestPlannedCapacityUsesTheMemoryHostsOfTheTypeReported(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
	pendingContainer(t, o.pool, dev, release, 1000, 4*gib)
	if r := planCapacity(t, o); r.Requested != 1 {
		t.Fatalf("plan %+v, want one host", r)
	}
	if got := requested(t, o); len(got) != 1 || !strings.HasPrefix(got[0], "m7i.large ") {
		t.Fatalf("requested %v, want an m7i.large by its nominal memory", got)
	}
	dbtest.Exec(t, o.pool, "delete from hosts")
	reported := fleetHost(t, o, compute.PhaseReady, "m7i.large", "i-0000000000000fa01")
	dbtest.Exec(t, o.pool, "update hosts set memory_bytes = 3 * (1::bigint << 30), session_epoch = 1 where id = $1", uuid.UUID(reported))
	if r := planCapacity(t, o); r.Requested != 1 {
		t.Fatalf("plan %+v, want one host", r)
	}
	if got := requested(t, o); len(got) != 1 || strings.HasPrefix(got[0], "m7i.large ") {
		t.Fatalf("requested %v, want a larger type than the m7i.large hosts report", got)
	}
}

func TestAnEmptyFleetBuysTheFloorsAsServingHostsAndReserves(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	spotPrices(t, o)
	if r := plan(t, o); r.Requested == 0 {
		t.Fatalf("plan %+v, want floors bought", r)
	}
	count := func(market, where string) int {
		return dbtest.One[int](t, o.pool, "select count(*) from hosts where phase = 'requested' and market = $1 and "+where, market)
	}
	for _, market := range []string{"spot", "on_demand"} {
		serving := count(market, "gpu_count = 0 and reserve_mode is null")
		reserves := count(market, "gpu_count = 0 and reserve_mode = 'hibernate'")
		others := count(market, "gpu_count = 0 and reserve_mode <> 'hibernate'")
		if serving == 0 || reserves == 0 || others > 0 {
			t.Errorf("%s CPU market bought %d serving hosts, %d reserves that hibernate and %d others", market, serving, reserves, others)
		}
	}
	models := dbtest.One[[]string](t, o.pool, `select coalesce(array_agg(gpu_type order by gpu_type), '{}') from hosts
where phase = 'requested' and gpu_count > 0 and market = 'spot' and reserve_mode = 'stop'`)
	if !slices.Equal(models, []string{"A10G", "L4", "T4"}) || count("on_demand", "gpu_count > 0") > 0 || count("spot", "gpu_count > 0") != 3 {
		t.Errorf("GPU reserves %v, want one stopping Spot reserve per model and nothing else", models)
	}
}

func TestSurplusReservesRetire(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	if err := o.compute.PublishAgentRelease(t.Context(), compute.AgentRelease{
		Version: "1.0.0", RolloutPercent: 100,
		SHA256: map[string]string{"amd64": strings.Repeat("a1", 32), "arm64": strings.Repeat("b2", 32)},
	}); err != nil {
		t.Fatal(err)
	}
	var reserves []uuid.UUID
	for _, instance := range []string{"i-0000000000000fb01", "i-0000000000000fb02", "i-0000000000000fb03", "i-0000000000000fb04"} {
		reserves = append(reserves, uuid.UUID(stoppedReserve(t, o, "c6a.4xlarge", instance)))
	}
	if r := plan(t, o); r.Retired != 2 || r.Resumed != 0 || r.Requested != 1 {
		t.Fatalf("plan %+v, want two of four reserves retired and a host bought for the slot", r)
	}
	for phase, want := range map[string]int{"terminating": 2, "stopped": 2} {
		if n := dbtest.One[int](t, o.pool, "select count(*) from hosts where id = any($1) and phase = $2", reserves, phase); n != want {
			t.Errorf("%d reserves %s, want %d", n, phase, want)
		}
	}
}

func settledFleet(t *testing.T, o owners) {
	t.Helper()
	plan(t, o)
	plan(t, o)
	dbtest.Exec(t, o.pool, `
update hosts set phase = case when reserve_mode is null then 'ready' else 'stopped' end,
       state = case when reserve_mode is null then 'online' else 'offline' end, last_seen_at = now(),
       phase_at = now() - interval '1 hour', prepared_agent_version = case when reserve_mode is null then null else '1.0.0' end,
       spot_request_id = case when reserve_mode is not null and market = 'spot' then 'sir-' || left(id::text, 8) end,
       image_evidence = case when reserve_mode = 'hibernate' then 'saved' else 'unavailable' end
where phase = 'requested'`)
}

func onDemandReserves(t *testing.T, o owners) (floor, large compute.HostID) {
	t.Helper()
	ids := dbtest.One[[]uuid.UUID](t, o.pool, `select coalesce(array_agg(id order by cpu_millis, id), '{}') from hosts
where reserve_mode is not null and market = 'on_demand'`)
	if len(ids) != 2 {
		t.Fatalf("on-demand reserves %v, want a floor and a large-shape one", ids)
	}
	return compute.HostID(ids[0]), compute.HostID(ids[1])
}

func largeBought(t *testing.T, o owners) int {
	t.Helper()
	return dbtest.One[int](t, o.pool, "select count(*)::int from hosts where phase = 'requested' and market = 'on_demand' and cpu_millis >= 8000")
}

func serveFromReserve(t *testing.T, o owners, host compute.HostID) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update hosts set phase = 'ready', state = 'online', last_seen_at = now(), phase_at = now(), reserve_mode = null where id = $1",
		uuid.UUID(host))
}

func placeOn(t *testing.T, o owners, container uuid.UUID, host compute.HostID) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update containers set state = 'ready', host_id = $2, assigned_at = now(), ready_at = now() where id = $1",
		container, uuid.UUID(host))
}

func TestAtZeroLoadEachCPUMarketHoldsAFloorReserveAndALargeShapeReserve(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	spotPrices(t, o)
	settledFleet(t, o)
	for _, market := range []compute.Market{compute.MarketSpot, compute.MarketOnDemand} {
		cpus := dbtest.One[[]int64](t, o.pool, `select coalesce(array_agg(cpu_millis order by cpu_millis), '{}') from hosts
where reserve_mode is not null and market = $1 and gpu_count = 0`, string(market))
		if len(cpus) != 2 || cpus[0] < 3000 || cpus[0] >= 8000 || cpus[1] < 8000 {
			t.Errorf("%s reserves of %v millicpus, want one for the 3 CPU floor and one of 8 CPU", market, cpus)
		}
	}
	if r := plan(t, o); r != (compute.PlanResult{}) {
		t.Fatalf("the settled fleet's next pass %+v, want nothing to do", r)
	}
}

func TestTheLargeShapeReserveHoldsTheDisksRecentWorkAttached(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	spotPrices(t, o)
	ws := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	disks := strings.TrimSuffix(strings.Repeat("{}, ", 12), ", ")
	release := newRelease(t, o.pool, ws, `{"disks": [`+disks+`]}`)
	dbtest.Exec(t, o.pool, `insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, rate_class, billing_owner,
    assigned_at, ready_at, stopped_at)
values ($1, $2, (select workload_id from releases where id = $2), 'stopped', 1, 1000, 1 << 30, 'auto', 'platform_fleet', now(), now(), now())`, ws, release)
	plan(t, o)
	if cpus := dbtest.One[int64](t, o.pool, `select coalesce(max(cpu_millis), 0) from hosts
where reserve_mode is not null and market = 'spot' and gpu_count = 0`); cpus < 12000 {
		t.Fatalf("largest Spot reserve %d millicpus, want twelve cores for twelve disks", cpus)
	}
}

func TestASmallBurstResumesTheFloorReserveAndBuysNoLargeOne(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	settledFleet(t, o)
	floor, large := onDemandReserves(t, o)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
	for range 3 {
		pendingContainer(t, o.pool, dev, release, 1000, gib)
	}

	if r := plan(t, o); r.Resumed != 1 || hostRowOf(t, o, floor).Phase != string(compute.PhaseResuming) {
		t.Fatalf("plan %+v, want the floor reserve resumed", r)
	}
	serveFromReserve(t, o, floor)
	plan(t, o)
	if h := hostRowOf(t, o, large); h.Phase != string(compute.PhaseStopped) || largeBought(t, o) != 0 {
		t.Fatalf("large-shape reserve %s, %d large hosts bought; want it stopped and none bought", h.Phase, largeBought(t, o))
	}
}

func TestAnEightCPURequestResumesTheLargeShapeReserve(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	settledFleet(t, o)
	floor, large := onDemandReserves(t, o)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 8000, 16*gib)

	if r := plan(t, o); r.Resumed != 1 || hostRowOf(t, o, large).Phase != string(compute.PhaseResuming) ||
		hostRowOf(t, o, floor).Phase != string(compute.PhaseStopped) {
		t.Fatalf("plan %+v, want only the large-shape reserve resumed", r)
	}
	if got := dbtest.One[uuid.UUID](t, o.pool, "select capacity_host_id from containers where id = $1", container); got != uuid.UUID(large) {
		t.Fatalf("container waits for %s, want the large-shape reserve", got)
	}
	serveFromReserve(t, o, large)
	placeOn(t, o, container, large)
	if plan(t, o); largeBought(t, o) != 0 {
		t.Fatal("bought a large host while the resumed one may still return")
	}
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '6 minutes' where id = $1", uuid.UUID(large))
	if plan(t, o); largeBought(t, o) != 1 {
		t.Fatalf("%d large hosts bought once the resumed one served past the keep window, want 1", largeBought(t, o))
	}
}

func TestABurstOnTheLargeShapeReserveBuysNoReplacementWithinTheKeepWindow(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	settledFleet(t, o)
	floor, large := onDemandReserves(t, o)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
	serveFromReserve(t, o, floor)
	placeOn(t, o, pendingContainer(t, o.pool, dev, release, 4000, 8*gib), floor)
	burst := pendingContainer(t, o.pool, dev, release, 1000, 8*gib)

	if r := plan(t, o); r.Resumed != 1 || hostRowOf(t, o, large).Phase != string(compute.PhaseResuming) {
		t.Fatalf("plan %+v, want the large-shape reserve resumed", r)
	}
	serveFromReserve(t, o, large)
	placeOn(t, o, burst, large)
	if plan(t, o); largeBought(t, o) != 0 {
		t.Fatal("bought a large host while the resumed one serves within the keep window")
	}
	dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", burst)
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '6 minutes' where id = $1", uuid.UUID(large))
	if plan(t, o); largeBought(t, o) != 0 {
		t.Fatal("bought a large host while the resumed one idles")
	}
	keepWindowPassed(t, o, "on_demand:cpu")
	if r := plan(t, o); r.Returned != 1 || hostRowOf(t, o, large).Phase != string(compute.PhasePreparing) || largeBought(t, o) != 0 {
		t.Fatalf("plan %+v, large host %s, %d large bought; want it back in the reserve and none bought",
			r, hostRowOf(t, o, large).Phase, largeBought(t, o))
	}
}

func floorBought(t *testing.T, o owners) int {
	t.Helper()
	return dbtest.One[int](t, o.pool, `select count(*) from hosts
where market = 'on_demand' and reserve_mode is not null and phase = 'requested' and cpu_millis < 16000`)
}

func TestABurstOnTheFloorReserveBuysNoReplacementWhileItCanReturn(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	settledFleet(t, o)
	floor, _ := onDemandReserves(t, o)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
	burst := pendingContainer(t, o.pool, dev, release, 1000, 8*gib)

	if r := plan(t, o); r.Resumed != 1 || hostRowOf(t, o, floor).Phase != string(compute.PhaseResuming) {
		t.Fatalf("plan %+v, want the floor reserve resumed", r)
	}
	serveFromReserve(t, o, floor)
	placeOn(t, o, burst, floor)
	if plan(t, o); floorBought(t, o) != 0 {
		t.Fatal("bought a floor reserve as soon as the floor went short")
	}
	dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", burst)
	plan(t, o)
	if plan(t, o); floorBought(t, o) != 0 {
		t.Fatal("bought a floor reserve while the idle resumed host is due back")
	}
	keepWindowPassed(t, o, "on_demand:cpu")
	if r := plan(t, o); r.Returned != 1 || hostRowOf(t, o, floor).Phase != string(compute.PhasePreparing) || floorBought(t, o) != 0 {
		t.Fatalf("plan %+v, floor host %s, %d floor reserves bought; want it back in the reserve and none bought",
			r, hostRowOf(t, o, floor).Phase, floorBought(t, o))
	}
}

func TestAfterABurstTheResumedHostReturnsAndTheWarmHostStays(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	settledFleet(t, o)
	floor, _ := onDemandReserves(t, o)
	warm := compute.HostID(dbtest.One[uuid.UUID](t, o.pool, `select id from hosts
where market = 'on_demand' and reserve_mode is null and phase = 'ready'`))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	burst := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, 8*gib)
	serveFromReserve(t, o, floor)
	placeOn(t, o, burst, floor)
	plan(t, o)
	dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", burst)
	if r := plan(t, o); r.Returned != 0 || r.Requested != 0 || r.Drained != 0 || hostRowOf(t, o, warm).Phase != string(compute.PhaseReady) {
		t.Fatalf("plan %+v, warm host %s; want the warm host kept and nothing else done yet", r, hostRowOf(t, o, warm).Phase)
	}
	keepWindowPassed(t, o, "on_demand:cpu")
	r := plan(t, o)
	if r.Returned != 1 || r.Requested != 0 || r.Drained != 0 || hostRowOf(t, o, floor).Phase != string(compute.PhasePreparing) ||
		hostRowOf(t, o, warm).Phase != string(compute.PhaseReady) {
		t.Fatalf("plan %+v, floor host %s, warm host %s; want the floor host back in the reserve, the warm host serving, nothing bought",
			r, hostRowOf(t, o, floor).Phase, hostRowOf(t, o, warm).Phase)
	}
}

func TestAFloorReserveBusyPastTheKeepWindowIsReplaced(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	settledFleet(t, o)
	floor, _ := onDemandReserves(t, o)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
	work := pendingContainer(t, o.pool, dev, release, 1000, 8*gib)
	plan(t, o)
	serveFromReserve(t, o, floor)
	placeOn(t, o, work, floor)
	plan(t, o)
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '6 minutes' where id = $1", uuid.UUID(floor))
	if plan(t, o); floorBought(t, o) != 1 {
		t.Fatalf("%d floor reserves bought while the resumed host stays busy past the keep window, want 1", floorBought(t, o))
	}
}

func TestAnAgentReleaseKeepsTheReserves(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	spotPrices(t, o)
	release := func(version, build string) {
		t.Helper()
		if err := o.compute.PublishAgentRelease(t.Context(), compute.AgentRelease{
			Version: version, RolloutPercent: 100, Build: build,
			SHA256: map[string]string{"amd64": strings.Repeat(version[2:3], 64)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	release("1.0.0", strings.Repeat("b", 64))
	settledFleet(t, o)
	release("1.1.0", strings.Repeat("b", 64))
	if r := plan(t, o); r.Retired != 0 || r.Requested != 0 {
		t.Fatalf("plan after a release of the same build %+v, want nothing retired or bought", r)
	}
	release("1.2.0", strings.Repeat("c", 64))
	if r := plan(t, o); r.Retired != 0 || r.Requested != 0 {
		t.Fatalf("plan after a release of another build %+v, want nothing retired or bought", r)
	}
}

func TestABurstOfFiveSmallStartsLeavesAtMostTwoHosts(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	settledFleet(t, o)
	warm := compute.HostID(dbtest.One[uuid.UUID](t, o.pool, `select id from hosts
where market = 'on_demand' and reserve_mode is null and phase = 'ready'`))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
	var burst []uuid.UUID
	for range 5 {
		burst = append(burst, pendingContainer(t, o.pool, dev, release, 1000, gib))
	}

	if r := plan(t, o); r.Resumed != 1 || r.Requested != 0 {
		t.Fatalf("plan %+v, want one reserve resumed and nothing bought", r)
	}
	resumed := compute.HostID(dbtest.One[uuid.UUID](t, o.pool, "select id from hosts where market = 'on_demand' and phase = 'resuming'"))
	serveFromReserve(t, o, resumed)
	placeOn(t, o, burst[0], warm)
	for _, c := range burst[1:] {
		placeOn(t, o, c, resumed)
	}
	if r := plan(t, o); r.Resumed != 0 || r.Requested != 0 {
		t.Fatalf("plan once the burst runs %+v, want no warm refill", r)
	}
	if n := dbtest.One[int](t, o.pool, `select count(*) from hosts where market = 'on_demand' and reserve_mode is null
and phase in ('requested', 'provisioning', 'booting', 'joining', 'resuming', 'ready')`); n > 2 {
		t.Fatalf("the burst left %d on-demand hosts, want at most two", n)
	}
}

func buildShape(t *testing.T) (cpuMillis, memoryBytes int64) {
	t.Helper()
	im, err := images.NewImages(nil, nil, nil, nil, images.Config{BuildCPU: 4000, PlatformTransferBackoff: images.PlatformTransferBackoff})
	if err != nil {
		t.Fatal(err)
	}
	reserved, memory, _ := im.BuildResources()
	return int64(reserved), memory
}

func buildContainer(t *testing.T, o owners, workspace uuid.UUID, state string, age time.Duration) uuid.UUID {
	t.Helper()
	seed := uuid.NewString()
	cpuMillis, memory := buildShape(t)
	return dbtest.One[uuid.UUID](t, o.pool, `
with image as (
    insert into images (digest, id, dockerfile, python_version, architecture)
    values (sha256($1::bytea), 'img_' || left(encode(sha256($1::bytea), 'hex'), 24), 'FROM x', '3.12', 'amd64') returning digest
), build as (
    insert into image_builds (id, image_digest, state, workspace_id, created_at, deadline_at)
    select uuidv7(- $4::interval), digest, 'building', $2, now() - $4::interval, now() + interval '1 hour' from image returning id
)
insert into containers (workspace_id, image_build_id, state, slots, cpu_millis, memory_bytes, assigned_at, stop_reason, stopped_at)
select $2, id, $3, 1, $5, $6,
       case when $3 <> 'pending' then now() - $4::interval end,
       case when $3 = 'stopped' then 'stopped' end, case when $3 = 'stopped' then now() end
from build returning id`, []byte(seed), workspace, state, age, cpuMillis, memory)
}

func TestABuildAfterIdleResumesAReserveAndLaunchesNothing(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	used(t, o)
	spotPrices(t, o)
	settledFleet(t, o)
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	reserves := dbtest.One[[]uuid.UUID](t, o.pool, "select array_agg(id) from hosts where market = 'spot' and reserve_mode is not null")
	build := buildContainer(t, o, dev, "pending", 0)

	r, err := o.compute.Plan(t.Context(), discard())
	if err != nil {
		t.Fatal(err)
	}
	if r.Resumed != 1 || r.Requested != 0 {
		t.Fatalf("plan %+v, want a Spot reserve resumed for the build and nothing bought", r)
	}
	if host := dbtest.One[uuid.UUID](t, o.pool, "select capacity_host_id from containers where id = $1", build); !slices.Contains(reserves, host) {
		t.Fatalf("the build waits for %s, want one of the Spot reserves %v", host, reserves)
	}
	if r := plan(t, o); r.Requested != 0 {
		t.Fatalf("plan once arrivals settled %+v, want nothing bought", r)
	}
}

func TestAConnectedAccountKeepsThePlatformsReserves(t *testing.T) {
	t.Parallel()
	bought := func(o owners) []string {
		plan(t, o)
		return dbtest.One[[]string](t, o.pool, `
select coalesce(array_agg(instance_type || ' ' || market || ' ' || coalesce(reserve_mode, 'serving') || ' ' || availability_zone_id
                          order by 1), '{}')
from hosts where phase = 'requested'`)
	}
	platform := newOwners(t, fleetConfig(compute.Fleet{}))
	setNetworks(t, platform, "platform", customerNetworks())
	spotPrices(t, platform)
	used(t, platform)
	o, _, customer := connectionFleet(t)
	spotPrices(t, o)
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)
	dev := newWorkspace(t, o.pool, "dev", alice)
	dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, dev)
	want, got := bought(platform), bought(o)
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("connected account bought %v, want the platform's %v", got, want)
	}
}
