package compute_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func launchFleet(t *testing.T) (owners, *ec2fake.Emulator, compute.AgentRelease) {
	t.Helper()
	emulator := ec2fake.NewEmulator(t)
	o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{})))
	return o, emulator, publish(t, o.compute)
}

func launched(t *testing.T) ec2fake.Handler {
	t.Helper()
	zones := map[string]string{}
	for _, n := range fleetNetworks() {
		for _, s := range n.Subnets {
			zones[s.ID] = s.Zone
		}
	}
	var n atomic.Int64
	return func(call ec2fake.Call) ec2fake.Reply {
		id := fmt.Sprintf("i-%017x", 0xa0000+n.Add(1))
		return runInstancesReply(id, call.Form.Get("InstanceType"), zones[call.Form.Get("SubnetId")])
	}
}

func launch(t *testing.T, o owners) int {
	t.Helper()
	n, err := o.compute.Launch(t.Context(), discard())
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	return n.Launched
}

func requestedHost(t *testing.T, o owners, workspace uuid.UUID, spec string) compute.HostID {
	t.Helper()
	pendingContainer(t, o.pool, workspace, newRelease(t, o.pool, workspace, spec), 1000, gib)
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("plan capacity %+v, want one host requested", result)
	}
	return compute.HostID(dbtest.One[uuid.UUID](t, o.pool, "select id from hosts where phase = 'requested' order by created_at desc limit 1"))
}

func requestedAs(t *testing.T, o owners, instanceType string, market compute.Market, set string) compute.HostID {
	t.Helper()
	typ, _ := compute.CatalogTypeNamed(instanceType)
	usable := typ.Usable(0)
	host := dbtest.One[uuid.UUID](t, o.pool, `
insert into hosts (name, state, kind, provider, phase, cpu_millis, memory_bytes, region, availability_zone, availability_zone_id,
    instance_type, market)
values ('h', 'offline', 'platform', 'aws', 'requested', $1, $2, 'us-east-2', 'us-east-2a', 'use2-az1', $3, $4) returning id`,
		int64(usable.CPUMillis), usable.MemoryBytes, instanceType, string(market))
	if set != "" {
		dbtest.Exec(t, o.pool, "update hosts set "+set+" where id = $1", host)
	}
	return compute.HostID(host)
}

func spotQuote(t *testing.T, o owners, region, zone, instanceType string, micros int64) {
	t.Helper()
	dbtest.Exec(t, o.pool, `insert into spot_prices (region, availability_zone_id, instance_type, hourly_micros, effective_at, observed_at)
values ($1, $2, $3, $4, now(), now())`, region, zone, instanceType, micros)
}

func runsByToken(emulator *ec2fake.Emulator) map[string]ec2fake.Call {
	calls := map[string]ec2fake.Call{}
	for _, c := range emulator.Calls("RunInstances") {
		calls[c.Form.Get("ClientToken")] = c
	}
	return calls
}

func TestLaunchRunsATaggedIdempotentInstanceThatEnrollsAsItsHost(t *testing.T) {
	t.Parallel()
	t.Run("work hosts", func(t *testing.T) {
		t.Parallel()
		o, emulator, release := launchFleet(t)
		emulator.On("RunInstances", launched(t))
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		spot := requestedHost(t, o, dev, `{}`)
		onDemand := requestedHost(t, o, dev, `{"placement": {"preemptible": false}}`)

		if n := launch(t, o); n != 2 {
			t.Fatalf("launched %d, want 2", n)
		}
		calls := runsByToken(emulator)
		for _, host := range []compute.HostID{spot, onDemand} {
			call, ok := calls[host.String()]
			if !ok {
				t.Fatalf("no RunInstances with client token %s among %d calls", host, len(calls))
			}
			form := call.Form
			tags := ec2fake.InstanceTags(form)
			if tags["lazycloud:fleet"] != "lazycloud-test" || tags["lazycloud:host-id"] != host.String() {
				t.Errorf("instance tags %v, want the fleet and host id", tags)
			}
			if s := form.Get("SubnetId"); s != "subnet-east-a" && s != "subnet-east-b" {
				t.Errorf("subnet %q, want a us-east-2 fleet subnet", s)
			}
			if form.Get("IamInstanceProfile.Name") != "lazycloud-node" || form.Get("MetadataOptions.HttpTokens") != "required" {
				t.Errorf("launch parameters %v, want the node role and IMDSv2", form)
			}
			data, err := base64.StdEncoding.DecodeString(form.Get("UserData"))
			if err != nil {
				t.Fatal(err)
			}
			for _, arg := range []string{
				"--cloud-host-id " + host.String(), "--agent-version " + release.Version, "--agent-sha256 " + release.SHA256["amd64"],
			} {
				if !strings.Contains(string(data), arg) {
					t.Errorf("user data lacks %s:\n%s", arg, data)
				}
			}
			if call.AccessKey != platformAccessKey {
				t.Errorf("platform launch signed by %q", call.AccessKey)
			}
		}
		if m := calls[spot.String()].Form.Get("InstanceMarketOptions.MarketType"); m != "spot" {
			t.Errorf("preemptible host market %q, want spot", m)
		}
		if m := calls[onDemand.String()].Form.Get("InstanceMarketOptions.MarketType"); m != "" {
			t.Errorf("on-demand host asked for market %q", m)
		}
		var phase, instance, zone string
		if err := o.pool.QueryRow(t.Context(), "select phase, instance_id, availability_zone from hosts where id = $1",
			uuid.UUID(spot)).Scan(&phase, &instance, &zone); err != nil {
			t.Fatal(err)
		}
		if phase != string(compute.PhaseProvisioning) || !strings.HasPrefix(instance, "i-") || !strings.HasPrefix(zone, "us-east-2") {
			t.Fatalf("launched host %s %q in %q, want provisioning with its instance and zone", phase, instance, zone)
		}
	})

	t.Run("hosts that stop keep a persistent Spot request they record", func(t *testing.T) {
		t.Parallel()
		o, emulator, ec2 := reserveFleet(t)
		spot := requestedAs(t, o, "m7i.large", compute.MarketSpot, "reserve_mode = 'hibernate'")
		plain := requestedAs(t, o, "m7i.large", compute.MarketOnDemand, "reserve_mode = 'stop'")
		// 192 GiB is over EC2's hibernation limit: it stops plainly.
		large := requestedAs(t, o, "g4dn.12xlarge", compute.MarketOnDemand, "reserve_mode = 'hibernate'")
		gpu := requestedAs(t, o, "g4dn.xlarge", compute.MarketSpot, "gpu_type = 'T4', gpu_count = 1")
		cpu := requestedAs(t, o, "m7i.large", compute.MarketSpot, "")
		if n := launch(t, o); n != 5 {
			t.Fatalf("launched %d, want 5", n)
		}
		calls := runsByToken(emulator)
		options := func(host compute.HostID, name string) string {
			return calls[host.String()].Form.Get("InstanceMarketOptions.SpotOptions." + name)
		}
		s := calls[spot.String()].Form
		if s.Get("HibernationOptions.Configured") != "true" || options(spot, "SpotInstanceType") != "persistent" ||
			options(spot, "InstanceInterruptionBehavior") != "hibernate" ||
			ec2fake.SpecTags(s, "spot-instances-request")["lazycloud:host-id"] != spot.String() {
			t.Errorf("Spot reserve launch %v, want hibernation and a persistent request tagged with its host", s)
		}
		for _, host := range []compute.HostID{plain, large} {
			f := calls[host.String()].Form
			if f.Get("HibernationOptions.Configured") != "" || f.Get("InstanceMarketOptions.MarketType") != "" {
				t.Errorf("plain reserve launch %v, want on demand without hibernation", f)
			}
		}
		if f := calls[gpu.String()].Form; options(gpu, "SpotInstanceType") != "persistent" ||
			options(gpu, "InstanceInterruptionBehavior") != "stop" || f.Get("InstanceInitiatedShutdownBehavior") != "stop" {
			t.Errorf("Spot GPU work launch %v, want a persistent request that stops", f)
		}
		if got := options(cpu, "SpotInstanceType"); got != "one-time" {
			t.Errorf("Spot CPU work launched on a %q request, want one-time", got)
		}
		for _, host := range []compute.HostID{spot, gpu} {
			var request, instance string
			if err := o.pool.QueryRow(t.Context(), "select coalesce(spot_request_id, ''), instance_id from hosts where id = $1",
				uuid.UUID(host)).Scan(&request, &instance); err != nil {
				t.Fatal(err)
			}
			if request == "" || request != ec2.Get(instance).SpotRequest {
				t.Errorf("host %s recorded request %q, want its persistent request", host, request)
			}
		}
		if !dbtest.One[bool](t, o.pool, "select hibernation_configured from hosts where id = $1", uuid.UUID(spot)) {
			t.Error("the Spot reserve did not record its hibernation")
		}
		if n := dbtest.One[int](t, o.pool, "select count(*)::int from hosts where id = any($1) and spot_request_id is null and not hibernation_configured",
			[]uuid.UUID{uuid.UUID(plain), uuid.UUID(large), uuid.UUID(cpu)}); n != 3 {
			t.Errorf("%d hosts recorded without a request or hibernation, want the plain reserves and the one-time host", n)
		}
	})
}

func launchAll(t *testing.T, o owners) {
	t.Helper()
	for range 20 {
		if dbtest.One[int64](t, o.pool, "select count(*) from hosts where phase = 'requested'") == 0 {
			return
		}
		launch(t, o)
	}
	t.Fatal("hosts still requested after 20 launch passes")
}

func refuseCapacity(ec2fake.Call) ec2fake.Reply {
	return ec2fake.Error(http.StatusInternalServerError, "InsufficientInstanceCapacity", "There is no Spot capacity available that matches your request.")
}

func refuseFirstPool(t *testing.T, code string) ec2fake.Handler {
	t.Helper()
	succeed := launched(t)
	return func(call ec2fake.Call) ec2fake.Reply {
		if _, err := uuid.Parse(call.Form.Get("ClientToken")); err == nil {
			return ec2fake.Error(http.StatusInternalServerError, code, "refused "+call.Form.Get("InstanceType"))
		}
		return succeed(call)
	}
}

func pool(call ec2fake.Call) string {
	return call.Form.Get("InstanceType") + " " + call.Form.Get("SubnetId") + " " + call.Form.Get("InstanceMarketOptions.MarketType")
}

const poolKey = "region || '/' || availability_zone_id || '/' || instance_type || '/' || market"

func TestARefusedPoolLaunchesTheNextPoolInTheSamePass(t *testing.T) {
	t.Parallel()
	refusedOnce := func(t *testing.T) (owners, *ec2fake.Emulator) {
		t.Helper()
		o, emulator, _ := launchFleet(t)
		emulator.On("RunInstances", refuseFirstPool(t, "InsufficientInstanceCapacity"))
		return o, emulator
	}
	moved := func(t *testing.T, o owners, emulator *ec2fake.Emulator) []ec2fake.Call {
		t.Helper()
		if n := launch(t, o); n != 1 {
			t.Fatalf("launched %d, want the host in its next pool", n)
		}
		calls := emulator.Calls("RunInstances")
		if len(calls) != 2 || pool(calls[0]) == pool(calls[1]) {
			var pools []string
			for _, c := range calls {
				pools = append(pools, pool(c))
			}
			t.Fatalf("launches %v, want the refused pool and then another", pools)
		}
		return calls
	}

	for _, code := range []string{"InsufficientInstanceCapacity", "MaxSpotInstanceCountExceeded", "SpotMaxPriceTooLow"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			o, emulator, _ := launchFleet(t)
			emulator.On("RunInstances", refuseFirstPool(t, code))
			alice := newUser(t, o.pool, "alice@example.com")
			host := requestedHost(t, o, newWorkspace(t, o.pool, "dev", alice), `{}`)
			bought := dbtest.One[string](t, o.pool, "select region || '/' || instance_type || '/' || market from hosts where id = $1", uuid.UUID(host))

			calls := moved(t, o, emulator)
			if !strings.HasPrefix(calls[1].Form.Get("ClientToken"), host.String()+"-") ||
				calls[1].Form.Get("InstanceMarketOptions.MarketType") != "spot" {
				t.Fatalf("second launch %v, want another Spot pool under a new token", calls[1].Form)
			}
			var phase, instanceType, zone string
			var memory int64
			if err := o.pool.QueryRow(t.Context(), "select phase, instance_type, memory_bytes, availability_zone_id from hosts where id = $1",
				uuid.UUID(host)).Scan(&phase, &instanceType, &memory, &zone); err != nil {
				t.Fatal(err)
			}
			next, _ := compute.CatalogTypeNamed(instanceType)
			if phase != string(compute.PhaseProvisioning) || instanceType != calls[1].Form.Get("InstanceType") || memory != next.Usable(0).MemoryBytes {
				t.Fatalf("host %s as %s with %d bytes, want provisioning in the pool launched with its capacity", phase, instanceType, memory)
			}
			cooled := dbtest.One[[]string](t, o.pool, "select array_agg(region || '/' || instance_type || '/' || market) from capacity_cooldowns")
			if len(cooled) != 1 || cooled[0] != bought {
				t.Fatalf("cooldowns %v, want only the refused pool %s", cooled, bought)
			}
			if code != "InsufficientInstanceCapacity" {
				return
			}
			if calls[0].Form.Get("InstanceType") != calls[1].Form.Get("InstanceType") ||
				calls[0].Form.Get("SubnetId") != "subnet-east-a" || calls[1].Form.Get("SubnetId") != "subnet-east-b" || zone != "use2-az2" {
				t.Fatalf("launches %q then %q recorded in %s, want the same type in the region's next zone", pool(calls[0]), pool(calls[1]), zone)
			}
			if cooledZone := dbtest.One[string](t, o.pool, "select availability_zone_id from capacity_cooldowns"); cooledZone != "use2-az1" {
				t.Fatalf("cooldown in zone %q, want only the refused zone", cooledZone)
			}
		})
	}

	t.Run("a Spot reserve keeps hibernation and its persistent request", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotPrices(t, o)
		host := requestedAs(t, o, "m7i.large", compute.MarketSpot, "reserve_mode = 'hibernate'")
		f := moved(t, o, emulator)[1].Form
		if !strings.HasPrefix(f.Get("ClientToken"), host.String()+"-") || f.Get("HibernationOptions.Configured") != "true" ||
			f.Get("InstanceMarketOptions.SpotOptions.SpotInstanceType") != "persistent" ||
			f.Get("InstanceMarketOptions.SpotOptions.InstanceInterruptionBehavior") != "hibernate" {
			t.Fatalf("next pool launch %v, want a hibernating persistent Spot request", f)
		}
	})

	t.Run("a reserve moves to the pool that costs least to keep stopped", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotQuote(t, o, "us-east-2", "use2-az1", "m7i.large", 40000)
		spotQuote(t, o, "us-east-2", "use2-az2", "m7i.large", 40000)
		spotQuote(t, o, "us-west-1", "usw1-az3", "m7i.large", 20000)
		requestedAs(t, o, "m7i.large", compute.MarketSpot, "reserve_mode = 'hibernate'")
		if calls := moved(t, o, emulator); calls[1].Form.Get("SubnetId") != "subnet-east-b" {
			t.Fatalf("the reserve moved to %q, want us-east-2b over the cheaper Spot price in us-west-1", pool(calls[1]))
		}
	})

	t.Run("a reserve does not step up a size", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotQuote(t, o, "us-east-2", "use2-az1", "m7i.large", 40000)
		spotQuote(t, o, "us-east-2", "use2-az2", "m7i.xlarge", 50000)
		host := requestedAs(t, o, "m7i.large", compute.MarketSpot, "reserve_mode = 'hibernate'")
		launch(t, o)
		for _, c := range emulator.Calls("RunInstances") {
			if c.Form.Get("InstanceType") != "m7i.large" {
				t.Fatalf("the reserve's walk launched %s, want m7i.large only", pool(c))
			}
		}
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseFailed) {
			t.Fatalf("reserve is %s, want failed", phase)
		}
	})

	t.Run("the next pool holds what the host was bought for", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotQuote(t, o, "us-east-2", "use2-az1", "r7i.2xlarge", 100000)
		spotQuote(t, o, "us-east-2", "use2-az2", "r7i.2xlarge", 150000)
		spotQuote(t, o, "us-east-2", "use2-az2", "c6a.2xlarge", 120000)
		host := requestedAs(t, o, "r7i.2xlarge", compute.MarketSpot, "holds_cpu_millis = 4000, holds_memory_bytes = 8::bigint << 30")
		if calls := moved(t, o, emulator); calls[1].Form.Get("InstanceType") != "c6a.2xlarge" {
			t.Fatalf("moved to %q, want c6a.2xlarge", pool(calls[1]))
		}
		small, _ := compute.CatalogTypeNamed("c6a.2xlarge")
		if memory := dbtest.One[int64](t, o.pool, "select memory_bytes from hosts where id = $1", uuid.UUID(host)); memory != small.Usable(0).MemoryBytes {
			t.Fatalf("host records %d bytes, want c6a.2xlarge's %d", memory, small.Usable(0).MemoryBytes)
		}
	})

	t.Run("the next pool has slots for its waiter's disks", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotQuote(t, o, "us-east-2", "use2-az1", "c6a.4xlarge", 100000)
		spotQuote(t, o, "us-east-2", "use2-az2", "c6a.2xlarge", 120000)
		spotQuote(t, o, "us-east-2", "use2-az2", "c6a.4xlarge", 200000)
		host := requestedAs(t, o, "c6a.4xlarge", compute.MarketSpot, "holds_cpu_millis = 2000, holds_memory_bytes = 4::bigint << 30")
		ws := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		release := newRelease(t, o.pool, ws, `{"disks": [{}, {}, {}, {}, {}, {}]}`)
		dbtest.Exec(t, o.pool, `insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, rate_class, capacity_host_id)
values ($1, $2, (select workload_id from releases where id = $2), 'pending', 1, 2000, 4 << 30, 'auto', $3)`, ws, release, uuid.UUID(host))
		if calls := moved(t, o, emulator); calls[1].Form.Get("InstanceType") != "c6a.4xlarge" {
			t.Fatalf("moved to %q, want c6a.4xlarge, which has six disk slots", pool(calls[1]))
		}
	})

	t.Run("the next pool has the processor its waiter's snapshot was taken on", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotQuote(t, o, "us-east-2", "use2-az1", "m7i.2xlarge", 100000)
		spotQuote(t, o, "us-east-2", "use2-az2", "m6a.2xlarge", 110000)
		spotQuote(t, o, "us-east-2", "use2-az2", "r7i.2xlarge", 150000)
		host := requestedAs(t, o, "m7i.2xlarge", compute.MarketSpot, "holds_cpu_millis = 1000, holds_memory_bytes = 1::bigint << 30")
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		intel, _ := compute.CatalogTypeNamed("m7i.2xlarge")
		waiting := pendingRestore(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), intel.Processor)
		dbtest.Exec(t, o.pool, "update containers set capacity_host_id = $2, capacity_wait = 'provisioning' where id = $1", waiting, uuid.UUID(host))
		if calls := moved(t, o, emulator); calls[1].Form.Get("InstanceType") != "r7i.2xlarge" {
			t.Fatalf("moved to %q, want r7i.2xlarge over the cheaper type with another processor", pool(calls[1]))
		}
	})

	t.Run("a rightsize tries only its own pool and keeps the host it would replace", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotPrices(t, o)
		replaced := dbtest.One[uuid.UUID](t, o.pool, `
insert into hosts (name, state, kind, provider, phase, cpu_millis, memory_bytes, region, availability_zone, availability_zone_id,
    instance_type, market, hourly_micros)
values ('old', 'online', 'platform', 'aws', 'ready', 16000, $1, 'us-west-1', 'us-west-1b', 'usw1-az1', 'c6i.8xlarge', 'spot', 200000)
returning id`, 64*gib)
		requestedAs(t, o, "c6a.2xlarge", compute.MarketSpot,
			fmt.Sprintf("replaces = '%s', holds_cpu_millis = 4000, holds_memory_bytes = 8::bigint << 30", replaced))
		if n := launch(t, o); n != 0 || len(emulator.Calls("RunInstances")) != 1 {
			t.Fatalf("launched %d after %d calls, want one refused call", n, len(emulator.Calls("RunInstances")))
		}
		if phase, _ := hostPhase(t, o.pool, compute.HostID(replaced)); phase != "ready" {
			t.Fatalf("replaced host is %s, want it kept", phase)
		}
		if !dbtest.One[bool](t, o.pool, "select rightsize_refused_at is not null from hosts where id = $1", replaced) {
			t.Fatal("rightsize refusal not recorded")
		}
	})

	t.Run("a pool whose quota is full is skipped", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		spotPrices(t, o)
		for _, typ := range []string{"m7i.8xlarge", "m7i.4xlarge", "m7i.2xlarge", "m7i.xlarge"} {
			dbtest.Exec(t, o.pool, `insert into hosts (name, state, kind, provider, phase, cpu_millis, memory_bytes, region, instance_type, market)
values ('busy', 'online', 'platform', 'aws', 'ready', 1000, 1::bigint << 30, 'us-east-2', $1, 'spot')`, typ)
		}
		dbtest.Exec(t, o.pool, "insert into fleet_quotas (owner, region, quota_class, market, vcpus, observed_at) values ('platform', 'us-east-2', 'standard', 'spot', 64, now())")
		requestedAs(t, o, "c6a.2xlarge", compute.MarketSpot, "")
		if subnet := moved(t, o, emulator)[1].Form.Get("SubnetId"); strings.HasPrefix(subnet, "subnet-east") {
			t.Fatalf("moved to %s, a pool over the us-east-2 Spot quota", subnet)
		}
	})

	t.Run("a purchase at a loss still moves", func(t *testing.T) {
		t.Parallel()
		o, emulator := refusedOnce(t)
		host := requestedAs(t, o, "g4dn.xlarge", compute.MarketOnDemand, "gpu_type = 'T4', gpu_count = 1, margin_waived = true")
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		waiting := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"resources": {"gpu": ["T4"]}}`), 1000, 4*gib)
		dbtest.Exec(t, o.pool, "update containers set capacity_host_id = $2, capacity_wait = 'provisioning' where id = $1", waiting, uuid.UUID(host))
		moved(t, o, emulator)
	})

	t.Run("when every pool refuses the host fails and the next pass buys no cooling pool", func(t *testing.T) {
		t.Parallel()
		o, emulator, _ := launchFleet(t)
		emulator.On("RunInstances", refuseCapacity)
		alice := newUser(t, o.pool, "alice@example.com")
		refused := requestedHost(t, o, newWorkspace(t, o.pool, "dev", alice), `{}`)
		offer := dbtest.One[string](t, o.pool, "select "+poolKey+" from hosts where id = $1", uuid.UUID(refused))

		if n := launch(t, o); n != 0 {
			t.Fatalf("launched %d with no capacity", n)
		}
		if phase, _ := hostPhase(t, o.pool, refused); phase != string(compute.PhaseRequested) {
			t.Fatalf("host is %s after one pass, want its walk to go on", phase)
		}
		if result := planCapacity(t, o); result.Requested != 0 {
			t.Fatalf("pass during the walk %+v, want no replacement", result)
		}
		launchAll(t, o)
		if phase, _ := hostPhase(t, o.pool, refused); phase != string(compute.PhaseFailed) {
			t.Fatalf("refused host is %s, want failed", phase)
		}
		cooled := dbtest.One[[]string](t, o.pool, "select array_agg("+poolKey+") from capacity_cooldowns where until > now()")
		if tried := len(emulator.Calls("RunInstances")); tried < 2 || len(cooled) != tried || !slices.Contains(cooled, offer) {
			t.Fatalf("%d pools tried, cooldowns on %v, want one on each including the bought offer %s", tried, cooled, offer)
		}
		planCapacity(t, o)
		bought := dbtest.One[[]string](t, o.pool, "select coalesce(array_agg("+poolKey+"), '{}') from hosts where phase = 'requested'")
		for _, b := range bought {
			if slices.Contains(cooled, b) {
				t.Fatalf("next pass bought %s, a pool that cools", b)
			}
		}
	})

	t.Run("a launch in a pool that was refused ends its cooldown", func(t *testing.T) {
		t.Parallel()
		o, emulator, _ := launchFleet(t)
		emulator.On("RunInstances", refuseCapacity)
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		host := requestedHost(t, o, dev, `{}`)
		offer := dbtest.One[string](t, o.pool, "select "+poolKey+" from hosts where id = $1", uuid.UUID(host))
		cooldowns := func() int {
			return dbtest.One[int](t, o.pool, "select count(*)::int from capacity_cooldowns where "+poolKey+" = $1", offer)
		}
		launchAll(t, o)
		if cooldowns() == 0 {
			t.Fatalf("the refused pool %s did not cool", offer)
		}
		dbtest.Exec(t, o.pool, "update capacity_cooldowns set until = now()")
		emulator.On("RunInstances", launched(t))
		if result := planCapacity(t, o); result.Requested != 1 {
			t.Fatalf("pass after the cooldowns %+v, want a host", result)
		}
		launchAll(t, o)
		again := dbtest.One[string](t, o.pool, "select "+poolKey+" from hosts where phase = 'provisioning'")
		if again != offer || cooldowns() != 0 {
			t.Fatalf("launched in %s with %d cooldowns left on %s, want a launch there to end its cooldown", again, cooldowns(), offer)
		}
	})
}

func TestALaunchWhoseClaimPassedLeavesTheHostToTheNewHolder(t *testing.T) {
	t.Parallel()
	for name, refuse := range map[string]bool{"EC2 launched": false, "EC2 refused": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o, emulator, _ := launchFleet(t)
			alice := newUser(t, o.pool, "alice@example.com")
			host := requestedHost(t, o, newWorkspace(t, o.pool, "dev", alice), `{}`)
			succeed := launched(t)
			emulator.On("RunInstances", func(call ec2fake.Call) ec2fake.Reply {
				if _, err := o.pool.Exec(t.Context(), "update hosts set action_token = gen_random_uuid() where id = $1", uuid.UUID(host)); err != nil {
					t.Error(err)
				}
				if refuse {
					return ec2fake.Error(http.StatusInternalServerError, "InsufficientInstanceCapacity", "refused")
				}
				return succeed(call)
			})
			if n := launch(t, o); n != 0 {
				t.Fatalf("launched %d for a host another claim holds", n)
			}
			runs := emulator.Calls("RunInstances")
			if len(runs) != 1 {
				t.Fatalf("%d launches, want the fenced one alone", len(runs))
			}
			var phase, instanceType string
			if err := o.pool.QueryRow(t.Context(), "select phase, instance_type from hosts where id = $1", uuid.UUID(host)).
				Scan(&phase, &instanceType); err != nil {
				t.Fatal(err)
			}
			if phase != string(compute.PhaseRequested) || instanceType != runs[0].Form.Get("InstanceType") {
				t.Fatalf("host %s as %s, want it requested where it was", phase, instanceType)
			}
			if terminated := len(emulator.Calls("TerminateInstances")); terminated != 0 {
				t.Fatalf("the launcher made %d terminations, want the fenced instance left to reconcile", terminated)
			}
		})
	}
}

func TestConnectionHostsLaunchTheBakedImageSharedWithTheirAccount(t *testing.T) {
	t.Parallel()
	images := &compute.NodeImages{CPU: map[string]string{"us-east-2": "ami-0baked"}}

	t.Run("a connection's host launches it through the connection's role", func(t *testing.T) {
		t.Parallel()
		emulator := ec2fake.NewEmulator(t)
		o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{PrincipalARN: platformPrincipal, Images: images})))
		publish(t, o.compute)
		customer := newCustomerAWS(emulator)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		ws := newWorkspace(t, o.pool, "prod", alice)
		dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, ws)
		emulator.On("ModifyImageAttribute", func(ec2fake.Call) ec2fake.Reply { return modifyImageAttributeReply() })
		emulator.On("RunInstances", launched(t))
		host := requestedHost(t, o, ws, `{}`)
		if n := launch(t, o); n != 1 {
			t.Fatalf("launched %d, want 1", n)
		}
		shares := emulator.Calls("ModifyImageAttribute")
		if len(shares) == 0 || shares[0].AccessKey != platformAccessKey || shares[0].Form.Get("ImageId") != "ami-0baked" ||
			shares[0].Form.Get("LaunchPermission.Add.1.UserId") != "111111111111" {
			t.Fatalf("ModifyImageAttribute calls %v, want the platform sharing ami-0baked with 111111111111", shares)
		}
		runs := emulator.Calls("RunInstances")
		if len(runs) != 1 || runs[0].Form.Get("ClientToken") != host.String() || runs[0].Form.Get("ImageId") != "ami-0baked" ||
			runs[0].AccessKey != assumedKey(conn.Active.RoleARN) {
			t.Fatalf("RunInstances calls %v, want ami-0baked launched through the connection role", runs)
		}
	})

	t.Run("a connection's reserve stops and starts through the connection's role", func(t *testing.T) {
		t.Parallel()
		o, emulator, customer := connectionFleet(t)
		ec2 := ec2fake.New(emulator)
		publish(t, o.compute)
		conn := connected(t, o, customer, newUser(t, o.pool, "alice@example.com"))
		host := requestedAs(t, o, "m7i.large", compute.MarketSpot,
			fmt.Sprintf("kind = 'connection', connection_id = '%s', reserve_mode = 'hibernate'", conn.ID))
		if n := launch(t, o); n != 1 {
			t.Fatalf("launched %d, want the reserve", n)
		}
		key := assumedKey(conn.Active.RoleARN)
		runs := emulator.Calls("RunInstances")
		if len(runs) != 1 || runs[0].AccessKey != key || runs[0].Form.Get("HibernationOptions.Configured") != "true" ||
			runs[0].Form.Get("InstanceMarketOptions.SpotOptions.SpotInstanceType") != "persistent" {
			t.Fatalf("RunInstances %v, want a hibernating persistent Spot reserve through the connection role", runs)
		}
		instance := dbtest.One[string](t, o.pool, "select instance_id from hosts where id = $1", uuid.UUID(host))
		ec2.Set(instance, func(i *ec2fake.Instance) { i.State, i.Launched = "running", time.Now().Add(-24*time.Hour) })
		dbtest.Exec(t, o.pool, "update hosts set phase = 'stopping', launch_lease_until = null where id = $1", uuid.UUID(host))
		if r := actuate(t, o); r.Stopped != 1 {
			t.Fatalf("actuate %+v, want the reserve hibernated", r)
		}
		ec2.Set(instance, func(i *ec2fake.Instance) { i.State = "stopped" })
		ec2.SetRequest(ec2.Get(instance).SpotRequest, func(r *ec2fake.SpotRequest) { r.State = "disabled" })
		expireLeases(t, o)
		actuate(t, o)
		if f := stopOf(t, o, host); f.Phase != "stopped" {
			t.Fatalf("reserve %+v, want stopped", f)
		}
		dbtest.Exec(t, o.pool, "update hosts set phase = 'resuming' where id = $1", uuid.UUID(host))
		expireLeases(t, o)
		if r := actuate(t, o); r.Started != 1 {
			t.Fatalf("actuate %+v, want the reserve started", r)
		}
		for _, action := range []string{"StopInstances", "StartInstances"} {
			calls := emulator.Calls(action)
			if len(calls) == 0 || slices.ContainsFunc(calls, func(c ec2fake.Call) bool { return c.AccessKey != key }) {
				t.Fatalf("%s %v, want every call through the connection role", action, calls)
			}
		}
	})
}

func TestARefusedConnectionLaunchWalksOnlyItsOwnNetworks(t *testing.T) {
	t.Parallel()
	emulator := ec2fake.NewEmulator(t)
	o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{
		PrincipalARN: platformPrincipal, Images: &compute.NodeImages{CPU: map[string]string{"us-east-2": "ami-0baked"}},
	})))
	publish(t, o.compute)
	customer := newCustomerAWS(emulator)
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)
	ws := newWorkspace(t, o.pool, "prod", alice)
	dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, ws)
	emulator.On("ModifyImageAttribute", func(ec2fake.Call) ec2fake.Reply { return modifyImageAttributeReply() })
	emulator.On("RunInstances", refuseFirstPool(t, "InsufficientInstanceCapacity"))
	requestedHost(t, o, ws, `{"placement": {"preemptible": false}}`)
	if n := launch(t, o); n != 1 {
		t.Fatalf("launched %d, want the connection host in its next pool", n)
	}
	requestedHost(t, o, newWorkspace(t, o.pool, "dev", alice), `{"placement": {"preemptible": false}}`)
	if n := launch(t, o); n != 1 {
		t.Fatalf("launched %d, want the platform host", n)
	}
	for _, c := range emulator.Calls("RunInstances") {
		subnet := c.Form.Get("SubnetId")
		own := c.AccessKey == assumedKey(conn.Active.RoleARN)
		platformSubnet := strings.HasPrefix(subnet, "subnet-east-") || strings.HasPrefix(subnet, "subnet-west-")
		if own == platformSubnet {
			t.Fatalf("launch into %s through the connection role %t, want each owner only in its own subnets", subnet, own)
		}
		if image := c.Form.Get("ImageId"); image != "ami-0baked" {
			t.Fatalf("launch into %s of image %s, want the region's baked image", subnet, image)
		}
	}
}

func TestLaunchErrorsRetryWithTheSameClientTokenUntilBounded(t *testing.T) {
	t.Parallel()
	o, emulator, _ := launchFleet(t)
	var failing atomic.Bool
	failing.Store(true)
	succeed := launched(t)
	emulator.On("RunInstances", func(call ec2fake.Call) ec2fake.Reply {
		if failing.Load() {
			return ec2fake.Error(http.StatusInternalServerError, "InternalError", "An internal error has occurred")
		}
		return succeed(call)
	})
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	host := requestedHost(t, o, dev, `{}`)

	launch(t, o)
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseRequested) {
		t.Fatalf("host after a transient error is %s, want requested for a retry", phase)
	}
	launch(t, o)
	if n := len(emulator.Calls("RunInstances")); n != 1 {
		t.Fatalf("%d launches while the first launcher's lease holds, want 1", n)
	}
	expireLeases(t, o)
	failing.Store(false)
	if n := launch(t, o); n != 1 {
		t.Fatalf("launched %d after the lease passed, want 1", n)
	}
	for _, c := range emulator.Calls("RunInstances") {
		if c.Form.Get("ClientToken") != host.String() {
			t.Fatalf("retry used client token %q, want the host id so AWS returns the same instance", c.Form.Get("ClientToken"))
		}
	}
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseProvisioning) {
		t.Fatalf("host is %s, want provisioning", phase)
	}

	failing.Store(true)
	stuck := requestedHost(t, o, dev, `{"placement": {"preemptible": false}}`)
	for attempt := 1; ; attempt++ {
		expireLeases(t, o)
		launch(t, o)
		phase, _ := hostPhase(t, o.pool, stuck)
		if phase == string(compute.PhaseFailed) {
			break
		}
		if phase != string(compute.PhaseRequested) || attempt == 20 {
			t.Fatalf("after %d failed attempts the host is %s, want it retried a bounded number of times and then failed", attempt, phase)
		}
	}
	if n := dbtest.One[int](t, o.pool, "select count(*)::int from capacity_cooldowns"); n != 0 {
		t.Fatalf("%d cooldowns after errors that were not capacity refusals", n)
	}
}

func TestAThrottledLaunchIsAskedAgainOnTheNextPass(t *testing.T) {
	t.Parallel()
	o, emulator, _ := launchFleet(t)
	var throttling atomic.Bool
	throttling.Store(true)
	succeed := launched(t)
	emulator.On("RunInstances", func(call ec2fake.Call) ec2fake.Reply {
		if throttling.Load() {
			return ec2fake.Error(http.StatusServiceUnavailable, "RequestLimitExceeded", "Request limit exceeded.")
		}
		return succeed(call)
	})
	alice := newUser(t, o.pool, "alice@example.com")
	host := requestedHost(t, o, newWorkspace(t, o.pool, "dev", alice), `{}`)

	for pass := range 20 {
		launch(t, o)
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseRequested) {
			t.Fatalf("host after %d throttled launches is %s, want requested", pass+1, phase)
		}
	}
	throttling.Store(false)
	if n := launch(t, o); n != 1 {
		t.Fatalf("launched %d on the first pass EC2 accepts, want 1", n)
	}
}

func TestLaunchesGoFirstToHostsWorkWaitsFor(t *testing.T) {
	t.Parallel()
	o, emulator, _ := launchFleet(t)
	emulator.On("RunInstances", launched(t))
	alice := newUser(t, o.pool, "alice@example.com")
	waited := requestedHost(t, o, newWorkspace(t, o.pool, "dev", alice), `{}`)
	dbtest.Exec(t, o.pool, `
insert into hosts (id, name, kind, provider, state, phase, phase_at, cpu_millis, memory_bytes, region, availability_zone,
                   availability_zone_id, instance_type, market, hourly_micros, architecture)
select uuidv7(), 'spare-' || n, kind, provider, state, phase, phase_at - interval '1 minute', cpu_millis, memory_bytes, region,
       availability_zone, availability_zone_id, instance_type, market, hourly_micros, architecture
from hosts cross join generate_series(1, 200) n where id = $1`, uuid.UUID(waited))

	launch(t, o)
	if phase, _ := hostPhase(t, o.pool, waited); phase != string(compute.PhaseProvisioning) {
		t.Fatalf("the host a container waits for is %s after a pass over older spares, want provisioning", phase)
	}
}

func TestLaunchesWaitUntilTheTargetReleaseIsTheServedOne(t *testing.T) {
	t.Parallel()
	emulator := ec2fake.NewEmulator(t)
	config := fleetConfig(emulatorFleet(emulator, compute.Fleet{}))
	config.ServedRelease = "1.1.0"
	o := newOwners(t, config)
	publish(t, o.compute)
	emulator.On("RunInstances", launched(t))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	host := requestedHost(t, o, dev, `{}`)

	if n := launch(t, o); n != 0 || len(emulator.Calls("RunInstances")) != 0 {
		t.Fatalf("launched %d to release 1.0.0 while the server serves 1.1.0", n)
	}
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseRequested) {
		t.Fatalf("waiting host is %s, want requested", phase)
	}
	if err := o.compute.PublishAgentRelease(t.Context(), compute.AgentRelease{Version: "1.1.0", SHA256: map[string]string{
		"amd64": "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3",
	}}); err != nil {
		t.Fatal(err)
	}
	if n := launch(t, o); n != 1 {
		t.Fatalf("launched %d once the served release is the target, want 1", n)
	}
	data, err := base64.StdEncoding.DecodeString(emulator.Calls("RunInstances")[0].Form.Get("UserData"))
	if err != nil || !strings.Contains(string(data), "--agent-version 1.1.0") {
		t.Fatalf("the launch did not install the served release: %v", err)
	}
}

func TestAPurchaseWhoseDemandEndedIsNotLaunched(t *testing.T) {
	t.Parallel()
	o, emulator, _ := launchFleet(t)
	emulator.On("RunInstances", launched(t))
	alice := newUser(t, o.pool, "alice@example.com")
	host := requestedHost(t, o, newWorkspace(t, o.pool, "dev", alice), `{"resources": {"gpu": ["`+soldGPU(t)+`"]}}`)
	dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stopped_at = now(), capacity_host_id = null where capacity_host_id = $1", uuid.UUID(host))
	plan(t, o)
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseDeleted) {
		t.Fatalf("purchase whose container stopped is %s, want deleted", phase)
	}
	launch(t, o)
	for _, c := range emulator.Calls("RunInstances") {
		if c.Form.Get("ClientToken") == uuid.UUID(host).String() {
			t.Fatal("launched a purchase nothing waits for")
		}
	}
}
