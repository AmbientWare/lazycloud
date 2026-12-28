package compute_test

import (
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func fleetNetworks() map[string]compute.Network {
	return map[string]compute.Network{
		"us-east-2": {VPCID: "vpc-east", SecurityGroupID: "sg-east", Subnets: []compute.Subnet{
			{ID: "subnet-east-a", Zone: "us-east-2a", ZoneID: "use2-az1"},
			{ID: "subnet-east-b", Zone: "us-east-2b", ZoneID: "use2-az2"},
		}},
		"us-west-1": {VPCID: "vpc-west", SecurityGroupID: "sg-west", Subnets: []compute.Subnet{
			{ID: "subnet-west-b", Zone: "us-west-1b", ZoneID: "usw1-az3"},
		}},
	}
}

func fleetConfig(f compute.Fleet) compute.Config {
	if f.Regions == nil {
		f.Regions = slices.Sorted(maps.Keys(fleetNetworks()))
	}
	if f.Name == "" {
		f.Name = "lazycloud-test"
	}
	if f.StorageRegion == "" {
		f.StorageRegion = "us-east-1"
	}
	f.AccountID = "111122223333"
	f.NodeRoleARN = "arn:aws:iam::111122223333:role/lazycloud-node"
	f.InstanceProfile = "lazycloud-node"
	return compute.Config{InstallURL: "https://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", Fleet: f}
}

func settle(t *testing.T, o owners) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update containers set created_at = created_at - interval '1 minute' where created_at > now() - interval '1 minute'")
}

func plan(t *testing.T, o owners) compute.PlanResult {
	t.Helper()
	settle(t, o)
	result, err := o.compute.Plan(t.Context(), discard())
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return result
}

func planCapacity(t *testing.T, o owners) compute.PlanResult {
	t.Helper()
	spotPrices(t, o)
	result := plan(t, o)
	result.Requested -= dbtest.One[int](t, o.pool, `
with floors as (
    delete from hosts h where h.phase = 'requested'
      and not exists (select 1 from containers c where c.capacity_host_id = h.id)
    returning 1
)
select count(*)::int from floors`)
	return result
}

func spotPrices(t *testing.T, o owners) {
	t.Helper()
	var regions, zones, types []string
	var prices []int64
	for region, network := range fleetNetworks() {
		for _, s := range network.Subnets {
			for _, typ := range compute.FleetCatalog() {
				if price, sold := typ.OnDemandMicros(region); sold {
					regions, zones, types, prices = append(regions, region), append(zones, s.ZoneID), append(types, typ.Name), append(prices, price*4/10)
				}
			}
		}
	}
	dbtest.Exec(t, o.pool, `
insert into spot_prices (region, availability_zone_id, instance_type, hourly_micros, effective_at, observed_at)
select unnest($1::text[]), unnest($2::text[]), unnest($3::text[]), unnest($4::bigint[]), now(), now()
on conflict (region, availability_zone_id, instance_type) do update set hourly_micros = excluded.hourly_micros, observed_at = now()`,
		regions, zones, types, prices)
}

func requested(t *testing.T, o owners) []string {
	t.Helper()
	rows, err := o.pool.Query(t.Context(), `
select instance_type || ' ' || market || ' ' || region || ' ' || availability_zone || ' ' || gpu_type
from hosts where phase = 'requested' order by 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func capacityWait(t *testing.T, o owners, container uuid.UUID) string {
	t.Helper()
	return dbtest.One[string](t, o.pool, "select coalesce(capacity_wait, '') from containers where id = $1", container)
}

func soldGPU(t *testing.T) string {
	t.Helper()
	for _, m := range billing.GPUModels() {
		if m.Enabled && slices.ContainsFunc(compute.FleetCatalog(), func(c compute.CatalogType) bool { return c.GPU == string(m.Type) }) {
			return string(m.Type)
		}
	}
	t.Skip("the rate card enables no model the catalog sells")
	return ""
}

func TestCapacityBuysAnOfferEachContainerAccepts(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	gpu := soldGPU(t)
	var containers []uuid.UUID
	for _, spec := range []string{
		`{}`,
		`{"placement": {"preemptible": false}}`,
		`{"resources": {"gpu": ["` + gpu + `"]}}`,
		`{"placement": {"region": "us-west"}}`,
		`{"placement": {"availability_zone": "use2-az2"}}`,
		`{"placement": {"region": "eu-central"}}`,
	} {
		containers = append(containers, pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, spec), 1000, gib))
	}

	if result := planCapacity(t, o); result.Requested != 5 || result.Limited != 0 {
		t.Fatalf("result %+v, want 5 hosts requested", result)
	}
	want := []string{
		"on_demand us-east-2 ",
		"spot us-east-2 ",
		"spot us-east-2 " + gpu,
		"spot us-east-2b ",
		"spot us-west-1 ",
	}
	got := dbtest.One[[]string](t, o.pool, `
select array_agg(h.market || ' ' || case when r.spec->'placement'->>'availability_zone' is null then h.region else h.availability_zone end ||
       ' ' || coalesce(h.gpu_type, ''))
from containers c join hosts h on h.id = c.capacity_host_id join releases r on r.id = c.release_id`)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("requested hosts\n%q\nwant\n%q", got, want)
	}
	for _, c := range containers[:5] {
		if w := capacityWait(t, o, c); w != string(compute.WaitProvisioning) {
			t.Errorf("container %s waits %q, want provisioning", c, w)
		}
	}
	if w := capacityWait(t, o, containers[5]); w != string(compute.WaitNoOffer) {
		t.Errorf("a container no fleet region serves waits %q, want %q", w, compute.WaitNoOffer)
	}
}

func TestCapacityPacksDemandOntoOneHostAndCountsHostsInFlight(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	release := newRelease(t, o.pool, dev, `{}`)
	pendingContainer(t, o.pool, dev, release, 250, 256<<20)
	pendingContainer(t, o.pool, dev, release, 1000, gib)
	pendingContainer(t, o.pool, dev, release, 250, 256<<20)
	packed := pendingContainer(t, o.pool, dev, release, 500, 256<<20)

	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("result %+v, want one host for all four", result)
	}
	if result := planCapacity(t, o); result.Requested != 0 {
		t.Fatalf("second pass requested %d more hosts for demand a host in flight covers", result.Requested)
	}
	late := pendingContainer(t, o.pool, dev, release, dbtest.One[int64](t, o.pool, `
select h.cpu_millis from hosts h join containers c on c.capacity_host_id = h.id where c.id = $1`, packed), gib)
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("result %+v, want one more host: the one in flight has no room for work its own size", result)
	}
	if w := capacityWait(t, o, late); w != string(compute.WaitProvisioning) {
		t.Fatalf("late container waits %q, want provisioning", w)
	}
}

func TestConcurrentCapacityPassesBuyEachHostOnce(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	for _, zone := range []string{"use2-az1", "use2-az2", "usw1-az3"} {
		pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"availability_zone": "`+zone+`"}}`), 1000, gib)
	}

	tx, err := o.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "select pg_advisory_xact_lock(hashtextextended('capacity', 0))"); err != nil {
		t.Fatal(err)
	}
	if result := planCapacity(t, o); !result.Skipped || result.Requested != 0 {
		t.Fatalf("pass under a held capacity lock: %+v, want skipped", result)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := o.compute.Plan(t.Context(), discard()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := dbtest.One[int](t, o.pool, `select count(distinct capacity_host_id) from containers c
join hosts h on h.id = c.capacity_host_id and h.phase = 'requested'`); n != 3 {
		t.Fatalf("concurrent passes bought %d hosts for the containers, want 3, one per container", n)
	}
	if same := dbtest.One[int](t, o.pool, "select count(*) - count(distinct name) from hosts where phase = 'requested'"); same != 0 {
		t.Fatalf("%d hosts bought share a name", same)
	}
	if result := plan(t, o); result.Requested != 0 {
		t.Fatalf("a pass after the concurrent ones %+v, want nothing more bought", result)
	}
}

func TestFleetLimitAndPurchasesExplainPendingTasks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, fleetConfig(compute.Fleet{MaxHosts: 2}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	preparing := fleetHost(t, o, compute.PhasePreparing, "m7i.2xlarge", "i-0000000000000fd02")
	dbtest.Exec(t, o.pool, "update hosts set reserve_mode = 'stop' where id = $1", uuid.UUID(preparing))
	deploy(t, o.pool, dev, "train", `{"max_pending_tasks": 10, "resources": {"cpu_millis": 1000, "memory_mib": 1024, "gpu": ["`+soldGPU(t)+`"]}}`)
	deploy(t, o.pool, dev, "report", `{"max_pending_tasks": 10, "resources": {"cpu_millis": 1000, "memory_mib": 1024}}`)
	train, err := submit(t, o, dev, "train", nil)
	if err != nil {
		t.Fatal(err)
	}
	report, err := submit(t, o, dev, "report", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := o.execution.Plan(ctx, discard()); err != nil || result.Created != 2 {
		t.Fatalf("plan: %+v %v, want a container per function", result, err)
	}
	place(t, o)

	if result := planCapacity(t, o); result.Requested != 1 || result.Limited != 1 {
		t.Fatalf("result %+v, want one host bought beside the reserve being prepared and one container held by the limit", result)
	}
	for task, want := range map[execution.TaskID]execution.PendingReason{
		train: execution.PendingProvisioningCompute, report: execution.PendingCapacityLimit,
	} {
		got, err := o.execution.GetTask(ctx, nil, identity.WorkspaceID(dev), task, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got.Pending == nil || got.Pending.Reason != want {
			t.Errorf("task %s pending %+v, want %s", task, got.Pending, want)
		}
	}
}

func TestTheArrivalBatchHoldsPurchasesUntilArrivalsSettle(t *testing.T) {
	t.Parallel()
	batch := compute.DefaultPolicy().Batch
	const ahead = -time.Minute
	stream := func(from, to time.Duration) []time.Duration {
		var ages []time.Duration
		for age := from; age >= to; age -= batch.Quiet / 2 {
			ages = append(ages, age)
		}
		return ages
	}
	for _, c := range []struct {
		name string
		ages []time.Duration
		held bool
	}{
		{"one still arriving", []time.Duration{ahead}, true},
		{"settled", []time.Duration{2 * batch.Quiet}, false},
		{"a stream still arriving", stream(ahead, ahead-batch.Max+batch.Quiet), true},
		{"a stream that began before the lookback and still arrives", stream(batch.Max+2*batch.Quiet, ahead), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			spotPrices(t, o)
			alice := newUser(t, o.pool, "alice@example.com")
			dev := newWorkspace(t, o.pool, "dev", alice)
			release := newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`)
			dbtest.Exec(t, o.pool, `
insert into containers (id, workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at)
select uuidv7(- a.age), $1, $2, r.workload_id, 'pending', 1, 1000, 1 << 30, now() - a.age
from releases r, unnest($3::interval[]) as a(age) where r.id = $2`, dev, release, c.ages)
			r, err := o.compute.Plan(t.Context(), discard())
			if err != nil {
				t.Fatal(err)
			}
			bought := dbtest.One[int](t, o.pool, "select count(*) from containers where capacity_wait = $1", string(compute.WaitProvisioning))
			if c.held != (r.BatchWait > 0) || c.held != (r.Requested == 0) || c.held == (bought > 0) {
				t.Fatalf("plan %+v with a host bought for %d containers, want purchases held: %t", r, bought, c.held)
			}
		})
	}
}

func TestCPUWorkNeverKeepsAGPUHostUp(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{
		Provider: compute.ProviderAWS, Market: compute.MarketSpot, CPU: 4000, Memory: 28 * gib, GPUType: "T4", GPUCount: 1,
		Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1", InstanceID: "i-gpu",
	})
	dbtest.Exec(t, o.pool, "update hosts set instance_type = 'g4dn.2xlarge', phase_at = now() - interval '1 hour' where id = $1", uuid.UUID(host))
	w := runningAttempt(t, o.pool, dev, newRelease(t, o.pool, dev, `{"kind": "function"}`), host)

	plan(t, o)
	var phase, container, attempt, task string
	var preemptions int
	if err := o.pool.QueryRow(t.Context(), `
select h.phase, c.state, a.state, t.status, t.preemptions
from attempts a
join containers c on c.id = a.container_id
join hosts h on h.id = c.host_id
join tasks t on t.id = a.task_id
where a.id = $1`, w.attempt).Scan(&phase, &container, &attempt, &task, &preemptions); err != nil {
		t.Fatal(err)
	}
	if phase != string(compute.PhaseDraining) || container != "stopped" || attempt != "lost" || task != "queued" || preemptions != 1 {
		t.Errorf("host %s, container %s, attempt %s, task %s after %d preemptions; want draining, stopped, lost, queued after one",
			phase, container, attempt, task, preemptions)
	}
}

func TestCapacityBuysTheProcessorASnapshotRestoresOn(t *testing.T) {
	t.Parallel()
	for _, typ := range compute.FleetCatalog() {
		if typ.Processor == "" {
			t.Errorf("the catalog names no processor for %s, so no snapshot taken there gets a host", typ.Name)
		}
	}
	processorOf := func(name string) cpu.Processor {
		t.Helper()
		typ, sold := compute.CatalogTypeNamed(name)
		if !sold {
			t.Fatalf("no catalog type %s", name)
		}
		return typ.Processor
	}
	amd, intel := processorOf("m6a.2xlarge"), processorOf("m7i.large")
	const hostProcessor = "select coalesce(h.processor, '') from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1"

	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	release := newRelease(t, o.pool, dev, `{}`)
	onAMD, onIntel := pendingRestore(t, o.pool, dev, release, amd), pendingRestore(t, o.pool, dev, release, intel)
	nowhere := pendingRestore(t, o.pool, dev, release, cpu.X86("GenuineIntel", 6, 1, true))
	unserved := pendingRestore(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"region": "eu-central"}}`), amd)
	if result := planCapacity(t, o); result.Requested != 2 {
		t.Fatalf("result %+v, want one host for each processor", result)
	}
	for container, want := range map[uuid.UUID]cpu.Processor{onAMD: amd, onIntel: intel} {
		bought := dbtest.One[string](t, o.pool, "select h.instance_type from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1", container)
		if got := processorOf(bought); got != want {
			t.Errorf("bought %s with %s for a snapshot taken on %s", bought, got, want)
		}
	}
	if w := capacityWait(t, o, nowhere); w != string(compute.WaitProcessor) {
		t.Errorf("a restore no sold type can run waits %q, want %q", w, compute.WaitProcessor)
	}
	if w := capacityWait(t, o, unserved); w != string(compute.WaitNoOffer) {
		t.Errorf("a restore in a region with no type at all waits %q, want %q", w, compute.WaitNoOffer)
	}

	const offer = "select region || '/' || instance_type || '/' || market from hosts where id = $1"
	bought := *capacityHost(t, o, onIntel)
	first := dbtest.One[string](t, o.pool, offer, bought)
	dbtest.Exec(t, o.pool, `update hosts set phase = 'ready', state = 'online', last_seen_at = now() + interval '1 hour', token_hash = sha256('t'),
	                processor = $2 where id = $1`, bought, string(amd))
	planCapacity(t, o)
	if again := *capacityHost(t, o, onIntel); again == bought || dbtest.One[string](t, o.pool, offer, again) == first {
		t.Errorf("the host bought for the snapshot came with another processor and the restore still waits for %s", first)
	}
	if got := dbtest.One[string](t, o.pool, hostProcessor, onIntel); got != string(intel) {
		t.Errorf("the next host has %q, want %s", got, intel)
	}
}
