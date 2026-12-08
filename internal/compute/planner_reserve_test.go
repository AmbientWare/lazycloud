package compute_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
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

func keepWindowPassed(t *testing.T, o owners) {
	t.Helper()
	dbtest.Exec(t, o.pool, `update fleet_markets set plan = jsonb_set(plan, '{holds,running,at}', to_jsonb(now() - make_interval(secs => $1)))
where market = 'on_demand:cpu'`, (3 * compute.DefaultPolicy().Keep).Seconds())
}

func idleHost(t *testing.T, o owners, typ, instance string) compute.HostID {
	t.Helper()
	host := fleetHost(t, o, compute.PhaseReady, typ, instance)
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '1 hour' where id = $1", uuid.UUID(host))
	return host
}

func staleMarkets(t *testing.T, o owners) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update fleet_markets set generated_at = now() - interval '1 hour'")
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

func TestAReserveWhoseAgentNeverAnswersFails(t *testing.T) {
	t.Parallel()
	t.Run("one that never answers is terminated", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		used(t, o)
		stuck := fleetHost(t, o, compute.PhasePreparing, "m7i.large", "i-0000000000000f601")
		updating := fleetHost(t, o, compute.PhasePreparing, "m7i.large", "i-0000000000000f602")
		recent := fleetHost(t, o, compute.PhasePreparing, "m7i.large", "i-0000000000000f603")
		dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - interval '1 day', reserve_mode = 'stop' where id = any($1)",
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
	})
	t.Run("one whose agent refuses the stop drains", func(t *testing.T) {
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
	})
}

func offerCooled(t *testing.T, o owners, typ string) bool {
	t.Helper()
	return dbtest.One[bool](t, o.pool, `select exists (select 1 from capacity_cooldowns where connection_key = 'platform'
and region = 'us-east-2' and instance_type = $1 and market = 'on_demand' and until > now())`, typ)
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
	p := compute.DefaultPolicy()
	warm := max(16_000, cpu.Millis(48_000*p.Spot.Warm.LoadPercent/100), p.Spot.Warm.Floor.CPUMillis)
	if spot := publishedMarket(t, o, true); spot.Load.CPUMillis != 48_000 || spot.WarmTarget.CPUMillis != warm ||
		!spot.StoppedTarget.Covers(p.Spot.Stopped.Floor) {
		t.Fatalf("Spot market %+v, want warm room of %d millicpus for the 16 CPU batch that ran or its share of 48 CPU, and the stopped floor", spot, warm)
	}
	if od := publishedMarket(t, o, false); od.WarmTarget != p.OnDemand.Warm.Floor || !od.StoppedTarget.Covers(p.OnDemand.Stopped.Floor) {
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
	t.Run("a container", func(t *testing.T) {
		t.Parallel()
		o, _, ec2 := reserveFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		host := stoppedReserve(t, o, "m7i.xlarge", "i-0000000000000f801")
		ec2.Add(ec2fake.Instance{ID: "i-0000000000000f801", State: "stopped", Type: "m7i.xlarge"}, host.String())
		container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)

		if r := planCapacity(t, o); r.Resumed != 1 || r.Requested != 0 {
			t.Fatalf("plan %+v, want the reserve resumed and nothing bought", r)
		}
		if h := hostRowOf(t, o, host); h.Phase != string(compute.PhaseResuming) || h.ReserveMode != nil {
			t.Fatalf("reserve %+v, want a requested resume to serve", h)
		}
		if w := capacityWait(t, o, container); w != string(compute.WaitProvisioning) {
			t.Fatalf("container waits %q, want provisioning", w)
		}
		if got := dbtest.One[uuid.UUID](t, o.pool, "select capacity_host_id from containers where id = $1", container); got != uuid.UUID(host) {
			t.Fatalf("container waits for %s, want the resumed reserve", got)
		}
		if r := planCapacity(t, o); r.Resumed != 0 || r.Requested != 0 {
			t.Fatalf("pass after the resume %+v, want the container waiting for the reserve", r)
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
	})
	t.Run("an image build that just arrived", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		used(t, o)
		spotPrices(t, o)
		settledFleet(t, o)
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		reserves := dbtest.One[[]uuid.UUID](t, o.pool, "select array_agg(id) from hosts where market = 'spot' and reserve_mode is not null")
		build := buildContainer(t, o, dev)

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
	})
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

func floorReserve(t *testing.T, o owners) compute.HostID {
	t.Helper()
	ids := dbtest.One[[]uuid.UUID](t, o.pool, `select coalesce(array_agg(id order by cpu_millis, id), '{}') from hosts
where reserve_mode is not null and market = 'on_demand'`)
	if len(ids) != 2 {
		t.Fatalf("on-demand reserves %v, want a floor and a large-shape one", ids)
	}
	return compute.HostID(ids[0])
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
		if len(cpus) != 2 || cpus[0] >= cpus[1] {
			t.Errorf("%s reserves of %v millicpus, want a floor reserve and a larger one", market, cpus)
		}
	}
	if r := plan(t, o); r != (compute.PlanResult{}) {
		t.Fatalf("the settled fleet's next pass %+v, want nothing to do", r)
	}

	held := dbtest.One[int](t, o.pool, "select count(*) from hosts where market = 'on_demand' and phase = 'stopped'")
	surplus := []string{"i-0000000000000fb01", "i-0000000000000fb02"}
	for _, instance := range surplus {
		stoppedReserve(t, o, "c6a.4xlarge", instance)
	}
	if r := plan(t, o); r.Retired != len(surplus) || r.Resumed != 0 || r.Requested != 0 {
		t.Fatalf("plan with %d reserves above the target %+v, want that many retired and nothing bought", len(surplus), r)
	}
	if n := dbtest.One[int](t, o.pool, "select count(*) from hosts where market = 'on_demand' and phase = 'stopped'"); n != held {
		t.Fatalf("%d on-demand reserves stay stopped, want the %d the target holds", n, held)
	}
	if n := dbtest.One[int](t, o.pool, "select count(*) from hosts where market = 'on_demand' and phase = 'terminating'"); n != len(surplus) {
		t.Fatalf("%d on-demand reserves terminating, want %d", n, len(surplus))
	}
	if r := plan(t, o); r != (compute.PlanResult{}) {
		t.Fatalf("the pass after the surplus retired %+v, want nothing to do", r)
	}
}

func floorBought(t *testing.T, o owners) int {
	t.Helper()
	return dbtest.One[int](t, o.pool, `select count(*) from hosts
where market = 'on_demand' and reserve_mode is not null and phase = 'requested' and cpu_millis < 16000`)
}

func TestABurstOnTheFloorReserveBuysNoReplacementWhileItCanReturn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		stops bool
	}{
		{"the work stops and the host returns", true},
		{"the work runs past the keep window and the reserve is replaced", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			used(t, o)
			settledFleet(t, o)
			floor := floorReserve(t, o)
			warm := compute.HostID(dbtest.One[uuid.UUID](t, o.pool, `select id from hosts
where market = 'on_demand' and reserve_mode is null and phase = 'ready'`))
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
			if !c.stops {
				dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - make_interval(secs => $2) where id = $1",
					uuid.UUID(floor), (3 * compute.DefaultPolicy().Keep).Seconds())
				if plan(t, o); floorBought(t, o) != 1 {
					t.Fatalf("%d floor reserves bought while the resumed host stays busy past the keep window, want 1", floorBought(t, o))
				}
				return
			}
			dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", burst)
			if r := plan(t, o); r.Returned != 0 || r.Requested != 0 || r.Drained != 0 || hostRowOf(t, o, warm).Phase != string(compute.PhaseReady) {
				t.Fatalf("plan %+v, warm host %s; want the warm host kept and nothing else done yet", r, hostRowOf(t, o, warm).Phase)
			}
			if plan(t, o); floorBought(t, o) != 0 {
				t.Fatal("bought a floor reserve while the idle resumed host is due back")
			}
			keepWindowPassed(t, o)
			next := dbtest.Listen(t, o.pool, database.ChannelHost)
			r := plan(t, o)
			back := hostRowOf(t, o, floor)
			if r.Returned != 1 || r.Requested != 0 || r.Drained != 0 || back.Phase != string(compute.PhasePreparing) || back.ReserveMode == nil ||
				hostRowOf(t, o, warm).Phase != string(compute.PhaseReady) {
				t.Fatalf("plan %+v, floor host %+v, warm host %s; want the floor host back in the reserve, the warm host serving, nothing bought",
					r, back, hostRowOf(t, o, warm).Phase)
			}
			if n := next(); n.Payload != floor.String() {
				t.Fatalf("host notification %+v, want one telling the returned host to prepare", n)
			}
		})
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

func buildShape(t *testing.T) (cpuMillis, memoryBytes int64) {
	t.Helper()
	im, err := images.NewImages(nil, nil, nil, nil, images.Config{BuildCPU: 4000, PlatformTransferBackoff: images.PlatformTransferBackoff})
	if err != nil {
		t.Fatal(err)
	}
	reserved, memory, _ := im.BuildResources()
	return int64(reserved), memory
}

func buildContainer(t *testing.T, o owners, workspace uuid.UUID) uuid.UUID {
	t.Helper()
	seed := uuid.NewString()
	cpuMillis, memory := buildShape(t)
	return dbtest.One[uuid.UUID](t, o.pool, `
with image as (
    insert into images (digest, id, dockerfile, python_version, architecture)
    values (sha256($1::bytea), 'img_' || left(encode(sha256($1::bytea), 'hex'), 24), 'FROM x', '3.12', 'amd64') returning digest
), build as (
    insert into image_builds (id, image_digest, state, workspace_id, deadline_at)
    select uuidv7(), digest, 'building', $2, now() + interval '1 hour' from image returning id
)
insert into containers (workspace_id, image_build_id, state, slots, cpu_millis, memory_bytes)
select $2, id, 'pending', 1, $3, $4 from build returning id`, []byte(seed), workspace, cpuMillis, memory)
}
