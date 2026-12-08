package compute_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type managedDB struct {
	id, release uuid.UUID
}

func newDatabase(t *testing.T, o owners, workspace uuid.UUID, size, region, zone string) managedDB {
	t.Helper()
	rows := dbtest.NewDatabase(t, o.pool, dbtest.Database{
		Workspace: workspace, Name: "orders-" + strings.ToLower(rand.Text()[:8]),
		Spec: apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindPod,
			Pod: &apitypes.PodSpec{
				Kind:     apitypes.PodKindDatabase,
				Database: &apitypes.PodDatabase{Engine: apitypes.Postgres, Size: size, Durable: true},
			},
			Placement: &apitypes.Placement{Preemptible: new(false)},
		},
		Volume: &dbtest.BlockVolume{Region: region, Zone: zone, SizeGiB: 10},
	})
	return managedDB{id: rows.ID, release: rows.Release}
}

func (db managedDB) pending(t *testing.T, o owners, workspace uuid.UUID) uuid.UUID {
	t.Helper()
	size, _ := compute.DatabaseSizeNamed(dbtest.One[string](t, o.pool, "select spec -> 'pod' -> 'database' ->> 'size' from releases where id = $1", db.release))
	return pendingContainer(t, o.pool, workspace, db.release, int64(size.CPUMillis), size.MemoryBytes)
}

func (db managedDB) resize(t *testing.T, o owners, size string) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update releases set spec = jsonb_set(spec, '{pod,database,size}', to_jsonb($2::text)) where id = $1", db.release, size)
}

type nodePlacement struct {
	region, zone, avoidZone string
}

func (db managedDB) place(t *testing.T, o owners, at nodePlacement) {
	t.Helper()
	dbtest.Exec(t, o.pool, `
update databases set place_region = nullif($2, ''), place_zone = nullif($3, ''), avoid_zone = nullif($4, '') where id = $1`,
		db.id, at.region, at.zone, at.avoidZone)
}

func (db managedDB) running(t *testing.T, o owners, workspace uuid.UUID, host compute.HostID) uuid.UUID {
	t.Helper()
	return dbtest.One[uuid.UUID](t, o.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
select $1, id, workload_id, 'ready', $3, 1, 1000, 1 << 30, now(), now() from releases where id = $2 returning id`,
		workspace, db.release, uuid.UUID(host))
}

func (db managedDB) host(t *testing.T, o owners, size compute.DatabaseSize, instance string) compute.HostID {
	t.Helper()
	host := compute.NewTestHost(t, o.pool, compute.TestHost{
		Provider: compute.ProviderAWS, Market: compute.MarketOnDemand, Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1",
		InstanceID: instance,
	})
	dbtest.Exec(t, o.pool, "update hosts set database_id = $2, instance_type = $3 where id = $1", uuid.UUID(host), db.id, size.InstanceType)
	return host
}

func databaseHosts(t *testing.T, o owners, db managedDB) int {
	t.Helper()
	return dbtest.One[int](t, o.pool, "select count(*)::int from hosts where database_id = $1 and phase not in ('draining', 'terminating', 'deleted', 'failed')", db.id)
}

func cheapestRegion(t *testing.T, instanceType string) string {
	t.Helper()
	typ, _ := compute.CatalogTypeNamed(instanceType)
	best, price := "", int64(0)
	for region := range fleetNetworks() {
		if p, sold := typ.OnDemandMicros(region); sold && (best == "" || p < price) {
			best, price = region, p
		}
	}
	return best
}

func TestAPendingDatabaseGetsOneOnDemandHostOfItsSizeWhereItsVolumeIs(t *testing.T) {
	t.Parallel()
	bought := func(t *testing.T, o owners, db managedDB, container uuid.UUID) (kind, instanceType, market, region, zone string, connection *uuid.UUID) {
		t.Helper()
		err := o.pool.QueryRow(t.Context(), `
select h.kind, h.instance_type, h.market, h.region, h.availability_zone, h.connection_id
from containers c join hosts h on h.id = c.capacity_host_id
where c.id = $1 and h.database_id = $2 and h.reserve_mode is null`, container, db.id).Scan(&kind, &instanceType, &market, &region, &zone, &connection)
		if err != nil {
			t.Fatalf("the host bought for the database: %v", err)
		}
		return kind, instanceType, market, region, zone, connection
	}

	t.Run("in the platform account, once", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		type want struct {
			db           managedDB
			container    uuid.UUID
			size         compute.DatabaseSize
			region, zone string
		}
		var wants []want
		for _, size := range compute.DatabaseSizes() {
			for _, at := range []struct{ region, zone string }{{"us-west-1", "us-west-1b"}, {"us-east-2", "us-east-2b"}, {"us-west-1", ""}, {}} {
				db := newDatabase(t, o, dev, size.Name, at.region, at.zone)
				wants = append(wants, want{db: db, container: db.pending(t, o, dev), size: size, region: at.region, zone: at.zone})
			}
		}
		if len(wants) == 0 {
			t.Fatal("the catalog sells no database size")
		}

		if result := planCapacity(t, o); result.Requested != len(wants) {
			t.Fatalf("plan %+v, want one host for each of %d databases", result, len(wants))
		}
		for _, w := range wants {
			kind, instanceType, market, region, zone, _ := bought(t, o, w.db, w.container)
			if kind != string(compute.KindPlatform) || instanceType != w.size.InstanceType || market != string(compute.MarketOnDemand) {
				t.Errorf("%s database got a %s %s %s host, want an on-demand platform %s", w.size.Name, kind, market, instanceType, w.size.InstanceType)
			}
			if w.zone != "" && zone != w.zone {
				t.Errorf("%s database with its volume in %s got a host in %s", w.size.Name, w.zone, zone)
			}
			if w.region != "" && region != w.region {
				t.Errorf("%s database with its volume or backup in %s got a host in %s", w.size.Name, w.region, region)
			}
			if w.region == "" && region != cheapestRegion(t, w.size.InstanceType) {
				t.Errorf("%s database with no volume yet got a host in %s, want the cheapest region", w.size.Name, region)
			}
			if got := capacityWait(t, o, w.container); got != string(compute.WaitProvisioning) {
				t.Errorf("%s database waits %q, want provisioning", w.size.Name, got)
			}
		}
		if result := planCapacity(t, o); result.Requested != 0 {
			t.Fatalf("a second pass requested %d more hosts", result.Requested)
		}
		for _, w := range wants {
			if n := databaseHosts(t, o, w.db); n != 1 {
				t.Errorf("%s database has %d hosts, want one", w.size.Name, n)
			}
		}
	})

	t.Run("where its node's placement says until its volume has a place", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		size := compute.DatabaseSizes()[0]
		type row struct {
			name         string
			volume, at   nodePlacement
			region, zone string
			wait         compute.CapacityWait
			db           managedDB
			container    uuid.UUID
		}
		rows := []*row{
			{name: "in the same zone", at: nodePlacement{region: "us-east-2", zone: "us-east-2b"}, region: "us-east-2", zone: "us-east-2b"},
			{name: "in a different zone than the first", at: nodePlacement{region: "us-east-2", avoidZone: "us-east-2a"}, region: "us-east-2", zone: "us-east-2b"},
			{name: "in a different zone than the second", at: nodePlacement{region: "us-east-2", avoidZone: "us-east-2b"}, region: "us-east-2", zone: "us-east-2a"},
			{name: "in the region alone", at: nodePlacement{region: "us-west-1"}, region: "us-west-1", zone: "us-west-1b"},
			{name: "in a different zone of a region that has one", at: nodePlacement{region: "us-west-1", avoidZone: "us-west-1b"}, wait: compute.WaitNoOffer},
			{name: "whose volume is in the zone to avoid", volume: nodePlacement{region: "us-east-2", zone: "us-east-2a"},
				at: nodePlacement{region: "us-east-2", avoidZone: "us-east-2a"}, region: "us-east-2", zone: "us-east-2a"},
		}
		met := 0
		for _, r := range rows {
			r.db = newDatabase(t, o, dev, size.Name, r.volume.region, r.volume.zone)
			r.db.place(t, o, r.at)
			r.container = r.db.pending(t, o, dev)
			if r.wait == "" {
				met++
			}
		}

		if result := planCapacity(t, o); result.Requested != met {
			t.Fatalf("plan %+v, want a host for each of the %d databases whose placement a zone can meet", result, met)
		}
		for _, r := range rows {
			if r.wait != "" {
				if got := capacityWait(t, o, r.container); got != string(r.wait) || databaseHosts(t, o, r.db) != 0 {
					t.Errorf("a database placed %s waits %q with %d hosts, want %q and none", r.name, got, databaseHosts(t, o, r.db), r.wait)
				}
				continue
			}
			_, _, _, region, zone, _ := bought(t, o, r.db, r.container)
			if region != r.region || zone != r.zone {
				t.Errorf("a database placed %s got a host in %s %s, want %s %s", r.name, region, zone, r.region, r.zone)
			}
		}
	})

	t.Run("in the connected account its workspace lives in", func(t *testing.T) {
		t.Parallel()
		o, _, customer := connectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		prod := newWorkspace(t, o.pool, "prod", alice)
		dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, prod)
		size := compute.DatabaseSizes()[0]
		db := newDatabase(t, o, prod, size.Name, "us-east-2", "us-east-2c")
		container := db.pending(t, o, prod)

		if result := planCapacity(t, o); result.Requested != 1 {
			t.Fatalf("plan %+v, want one host", result)
		}
		kind, instanceType, market, _, zone, connection := bought(t, o, db, container)
		if kind != string(compute.KindConnection) || connection == nil || *connection != conn.ID || instanceType != size.InstanceType ||
			market != string(compute.MarketOnDemand) || zone != "us-east-2c" {
			t.Fatalf("got a %s %s %s host in %s for connection %v, want an on-demand %s in the customer's us-east-2c", kind, market, instanceType, zone,
				connection, size.InstanceType)
		}
	})
}

func marketTargets(t *testing.T, o owners) map[compute.ReserveMarket][3]compute.FleetCapacity {
	t.Helper()
	markets, err := o.compute.PublishedPlan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[compute.ReserveMarket][3]compute.FleetCapacity{}
	for _, m := range markets {
		out[compute.ReserveMarket{Preemptible: m.Preemptible, GPU: m.GPUType}] = [3]compute.FleetCapacity{m.Load, m.WarmTarget, m.StoppedTarget}
	}
	return out
}

func TestDatabaseStartsLeaveEveryMarketsTargetUnchanged(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	spotPrices(t, o)
	plan(t, o)
	before := marketTargets(t, o)
	if len(before) == 0 {
		t.Fatal("no market was planned")
	}
	sizes := compute.DatabaseSizes()
	largest := sizes[len(sizes)-1]
	for range 3 {
		started := newDatabase(t, o, dev, largest.Name, "us-east-2", "us-east-2a")
		host := started.host(t, o, largest, "")
		dbtest.Exec(t, o.pool, "update containers set cpu_millis = $2, memory_bytes = $3 where id = $1",
			started.running(t, o, dev, host), int64(largest.CPUMillis), largest.MemoryBytes)
	}
	waiting := newDatabase(t, o, dev, largest.Name, "us-east-2", "us-east-2a")
	waiting.pending(t, o, dev)
	dbtest.Exec(t, o.pool, "update fleet_markets set generated_at = generated_at - interval '1 hour'")
	requestedBefore := len(requested(t, o))

	plan(t, o)
	if n := dbtest.One[int](t, o.pool, "select count(*)::int from fleet_markets where generated_at < now() - interval '30 minutes'"); n != 0 {
		t.Fatalf("%d markets were not planned again", n)
	}
	after := marketTargets(t, o)
	for market, want := range before {
		if got := after[market]; got != want {
			t.Errorf("market %+v load and targets %+v, want %+v as before the databases started", market, got, want)
		}
	}
	if n := len(requested(t, o)) - requestedBefore; n != 1 || databaseHosts(t, o, waiting) != 1 {
		t.Fatalf("%d hosts requested, want only the waiting database's", n)
	}
}

func TestAnIdleDatabaseHostDrainsOnlyAfterItsWindow(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := compute.DatabaseSizes()[0]
	inside, past := compute.DedicatedIdle/2, 2*compute.DedicatedIdle
	type row struct {
		name     string
		ready    time.Duration
		stopped  time.Duration
		running  bool
		pending  bool
		want     compute.Phase
		host     compute.HostID
		waits    uuid.UUID
		database managedDB
	}
	rows := []*row{
		{name: "never used, ready inside the window", ready: inside, want: compute.PhaseReady},
		{name: "never used, ready past the window", ready: past, want: compute.PhaseDraining},
		{name: "its container stopped inside the window", ready: past, stopped: inside, want: compute.PhaseReady},
		{name: "its container stopped past the window", ready: 2 * past, stopped: past, want: compute.PhaseDraining},
		{name: "past the window while its container runs", ready: past, running: true, want: compute.PhaseReady},
		{name: "past the window with its next container pending", ready: 2 * past, stopped: past, pending: true, want: compute.PhaseReady},
	}
	for n, r := range rows {
		r.database = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
		r.host = r.database.host(t, o, size, "i-0000000000000d00"+string(rune('1'+n)))
		idleFor(t, o, r.host, r.ready)
		if r.stopped > 0 {
			dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stopped_at = now() - make_interval(secs => $2) where id = $1",
				r.database.running(t, o, dev, r.host), r.stopped.Seconds())
		}
		if r.running {
			r.database.running(t, o, dev, r.host)
		}
		if r.pending {
			r.waits = r.database.pending(t, o, dev)
		}
	}

	if result := planCapacity(t, o); result.Requested != 0 {
		t.Fatalf("plan %+v, want no host requested for a database that has one", result)
	}
	for _, r := range rows {
		if phase, _ := hostPhase(t, o.pool, r.host); phase != string(r.want) {
			t.Errorf("host %s is %s, want %s", r.name, phase, r.want)
		}
		if r.pending {
			if got := dbtest.One[*uuid.UUID](t, o.pool, "select capacity_host_id from containers where id = $1", r.waits); got == nil || *got != uuid.UUID(r.host) {
				t.Errorf("host %s: the pending container waits for host %v, want its database's", r.name, got)
			}
		}
	}
}

func TestADatabaseHostThatNoLongerSuitsItsDatabaseDrainsOnceItRunsNothing(t *testing.T) {
	t.Parallel()
	sizes := compute.DatabaseSizes()
	if len(sizes) < 2 {
		t.Skip("a resize needs two sizes")
	}
	from, to := sizes[0], sizes[1]
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	type row struct {
		name     string
		change   func(managedDB)
		running  bool
		want     compute.Phase
		host     compute.HostID
		database managedDB
	}
	resize := func(db managedDB) { db.resize(t, o, to.Name) }
	rows := []*row{
		{name: "resized and idle", change: resize, want: compute.PhaseDraining},
		{name: "resized while its container runs", change: resize, running: true, want: compute.PhaseReady},
		{name: "whose volume is in another zone", change: func(db managedDB) {
			dbtest.Exec(t, o.pool, "update block_volumes set zone = 'us-east-2b' where id = (select block_volume_id from databases where id = $1)", db.id)
		}, want: compute.PhaseDraining},
		{name: "whose database is deleted", change: func(db managedDB) {
			dbtest.Exec(t, o.pool, "update databases set deleted_at = now() where id = $1", db.id)
		}, want: compute.PhaseDraining},
		{name: "unchanged", change: func(managedDB) {}, want: compute.PhaseReady},
	}
	for n, r := range rows {
		r.database = newDatabase(t, o, dev, from.Name, "us-east-2", "us-east-2a")
		r.host = r.database.host(t, o, from, "i-0000000000000e00"+string(rune('1'+n)))
		if r.running {
			r.database.running(t, o, dev, r.host)
		}
		r.change(r.database)
	}
	resized := rows[0].database
	next := resized.pending(t, o, dev)

	if result := planCapacity(t, o); result.Requested != 0 {
		t.Fatalf("plan %+v, want the replacement to wait for the old host to leave", result)
	}
	for _, r := range rows {
		if phase, _ := hostPhase(t, o.pool, r.host); phase != string(r.want) {
			t.Errorf("host %s is %s, want %s", r.name, phase, r.want)
		}
	}
	if got := capacityWait(t, o, next); got != string(compute.WaitDeferred) {
		t.Errorf("the resized database's container waits %q, want %q", got, compute.WaitDeferred)
	}
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("plan %+v, want the resized database's new host", result)
	}
	if got := dbtest.One[string](t, o.pool, "select h.instance_type from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1", next); got != to.InstanceType {
		t.Fatalf("the resized database's new host is a %s, want %s", got, to.InstanceType)
	}
}

func TestDatabaseHostsCountInTheVCPUQuota(t *testing.T) {
	t.Parallel()
	size := compute.DatabaseSizes()[0]
	typ, _ := compute.CatalogTypeNamed(size.InstanceType)
	class, _ := compute.QuotaClassOf(size.InstanceType)
	for _, c := range []struct {
		name     string
		held     bool
		database bool
	}{
		{"a database over the quota waits as quota", false, true},
		{"a database waits while another database's host holds the quota", true, true},
		{"other work waits while a database's host holds the quota", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			room := int64(0)
			if c.held {
				newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a").host(t, o, size, "i-0000000000000f001")
				room = typ.VCPUs()
			}
			for region := range fleetNetworks() {
				vcpus := int64(0)
				if region == "us-east-2" {
					vcpus = room
				}
				dbtest.Exec(t, o.pool, "insert into fleet_quotas (owner, region, quota_class, market, vcpus, observed_at) values ('platform', $1, $2, 'on_demand', $3, now())",
					region, string(class), vcpus)
			}
			var container uuid.UUID
			if c.database {
				container = newDatabase(t, o, dev, size.Name, "", "").pending(t, o, dev)
			} else {
				container = pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 500, gib)
			}

			if result := planCapacity(t, o); result.Requested != 0 {
				t.Fatalf("plan %+v, want nothing bought over the quota", result)
			}
			if got := capacityWait(t, o, container); got != string(compute.WaitQuota) {
				t.Fatalf("the container waits %q, want %q", got, compute.WaitQuota)
			}
		})
	}
}

func TestADatabaseHostLaunchesAsADatabaseHostInItsPool(t *testing.T) {
	t.Parallel()
	size := compute.DatabaseSizes()[0]
	const setting = "LAZYCLOUD_DATABASE_HOST=1"
	userData := func(t *testing.T, call ec2fake.Call) string {
		t.Helper()
		data, err := base64.StdEncoding.DecodeString(call.Form.Get("UserData"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	requestedFor := func(t *testing.T, o owners, workspace uuid.UUID, region, zone string, at nodePlacement) (managedDB, compute.HostID) {
		t.Helper()
		db := newDatabase(t, o, workspace, size.Name, region, zone)
		db.place(t, o, at)
		db.pending(t, o, workspace)
		if result := planCapacity(t, o); result.Requested != 1 {
			t.Fatalf("plan %+v, want one host", result)
		}
		return db, compute.HostID(dbtest.One[uuid.UUID](t, o.pool, "select id from hosts where database_id = $1", db.id))
	}

	t.Run("tagged for its database with the agent's database host setting, which no other host gets", func(t *testing.T) {
		t.Parallel()
		o, emulator, _ := launchFleet(t, compute.Fleet{})
		emulator.On("RunInstances", launched(t))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		db, bound := requestedFor(t, o, dev, "us-east-2", "us-east-2a", nodePlacement{})
		other := requestedHost(t, o, dev, `{"placement": {"preemptible": false}}`)
		if n := launch(t, o); n != 2 {
			t.Fatalf("launched %d, want 2", n)
		}
		calls := runsByToken(emulator)
		call := calls[bound.String()]
		if tags := ec2fake.InstanceTags(call.Form); tags["lazycloud:database"] != db.id.String() || tags["lazycloud:fleet"] != "lazycloud-test" {
			t.Errorf("instance tags %v, want the fleet and the database", tags)
		}
		if call.Form.Get("InstanceType") != size.InstanceType || call.Form.Get("InstanceMarketOptions.MarketType") != "" ||
			call.Form.Get("SubnetId") != "subnet-east-a" {
			t.Errorf("launch %v, want an on-demand %s in the volume's zone", call.Form, size.InstanceType)
		}
		data := userData(t, call)
		if set, install := strings.Index(data, setting), strings.Index(data, "/install/agent"); set < 0 || install < set {
			t.Errorf("user data does not set %s before the agent installs:\n%s", setting, data)
		}
		if plain := calls[other.String()]; strings.Contains(userData(t, plain), setting) || ec2fake.InstanceTags(plain.Form)["lazycloud:database"] != "" {
			t.Errorf("a host bought for other work launched as a database host: %v", plain.Form)
		}
	})

	for _, c := range []struct {
		name         string
		region, zone string
		at           nodePlacement
		launched     int
		onlySubnets  []string
	}{
		{name: "a refused launch stays in the volume's zone and fails", region: "us-east-2", zone: "us-east-2a"},
		{name: "a refused launch stays in the region of the backup its volume restores from and fails", region: "us-west-1"},
		{name: "a refused launch with no volume yet moves to another zone of the same type", launched: 1},
		{name: "a refused launch of a node placed in a zone stays there and fails", at: nodePlacement{region: "us-east-2", zone: "us-east-2b"},
			onlySubnets: []string{"subnet-east-b"}},
		{name: "a refused launch of a node kept out of a zone does not move into it and fails",
			at: nodePlacement{region: "us-east-2", avoidZone: "us-east-2a"}, onlySubnets: []string{"subnet-east-b"}},
		{name: "a refused launch of a node placed in a region moves to the region's other zone", at: nodePlacement{region: "us-east-2"},
			launched: 1, onlySubnets: []string{"subnet-east-a", "subnet-east-b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, emulator, _ := launchFleet(t, compute.Fleet{})
			emulator.On("RunInstances", refuseFirstPool(t, "InsufficientInstanceCapacity"))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			db, host := requestedFor(t, o, dev, c.region, c.zone, c.at)
			if n := launch(t, o); n != c.launched {
				t.Fatalf("launched %d, want %d", n, c.launched)
			}
			calls := emulator.Calls("RunInstances")
			if len(calls) != 1+c.launched {
				t.Fatalf("%d launches, want %d", len(calls), 1+c.launched)
			}
			for _, call := range calls {
				if call.Form.Get("InstanceType") != size.InstanceType || call.Form.Get("InstanceMarketOptions.MarketType") != "" {
					t.Errorf("launch %s, want an on-demand %s", pool(call), size.InstanceType)
				}
				if c.onlySubnets != nil && !slices.Contains(c.onlySubnets, call.Form.Get("SubnetId")) {
					t.Errorf("launch %s, want it in one of %v", pool(call), c.onlySubnets)
				}
			}
			if c.launched == 1 && calls[0].Form.Get("SubnetId") == calls[1].Form.Get("SubnetId") {
				t.Errorf("the launch was retried in the refused subnet %s", calls[0].Form.Get("SubnetId"))
			}
			want := compute.PhaseFailed
			if c.launched == 1 {
				want = compute.PhaseProvisioning
			}
			if phase, _ := hostPhase(t, o.pool, host); phase != string(want) {
				t.Errorf("the host is %s, want %s", phase, want)
			}
			if c.launched == 1 {
				return
			}
			result := planCapacity(t, o)
			wait := dbtest.One[string](t, o.pool, `
select coalesce(c.capacity_wait, '') from containers c join databases d on d.workload_id = c.workload_id
where d.id = $1 and c.state = 'pending'`, db.id)
			if result.Requested != 0 || wait != string(compute.WaitCooldown) {
				t.Errorf("the pass after the failed launch requested %d hosts and its container waits %q, want none and %q",
					result.Requested, wait, compute.WaitCooldown)
			}
		})
	}
}

func silentFor(t *testing.T, o owners, host compute.HostID, state compute.HostState, silent time.Duration) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update hosts set state = $2, last_seen_at = now() - make_interval(secs => $3) where id = $1",
		uuid.UUID(host), string(state), silent.Seconds())
}

func TestADatabaseHostIsLostOnlyAfterItsLongerSilence(t *testing.T) {
	t.Parallel()
	o, _, ec2 := reserveFleet(t)
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := compute.DatabaseSizes()[0]
	dbtest.ServingServer(t, o.pool)
	oneServerRestart := compute.LivenessTimeout + (compute.DatabaseLivenessTimeout-compute.LivenessTimeout)/2
	type row struct {
		name   string
		bound  bool
		silent time.Duration
		lost   bool
		host   compute.HostID
	}
	rows := []*row{
		{name: "another host silent through one server's restart", silent: oneServerRestart, lost: true},
		{name: "a database's host silent through one server's restart", bound: true, silent: oneServerRestart},
		{name: "a database's host silent past its timeout", bound: true, silent: compute.DatabaseLivenessTimeout + compute.LivenessTimeout, lost: true},
	}
	for n, r := range rows {
		instance := "i-0000000000000c20" + string(rune('1'+n))
		if r.bound {
			r.host = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a").host(t, o, size, instance)
		} else {
			r.host = cloudHost(t, o, compute.MarketOnDemand, instance)
		}
		ec2.Add(ec2fake.Instance{ID: instance, State: "running"}, r.host.String())
		silentFor(t, o, r.host, compute.HostOnline, r.silent)
	}

	stale, err := compute.StaleHosts(t.Context(), o.pool, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		listed := slices.ContainsFunc(stale, func(h compute.StaleHost) bool { return h.ID == r.host })
		tx, err := o.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		marked, err := compute.MarkLost(t.Context(), tx, r.host)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if listed != r.lost || marked != r.lost {
			t.Errorf("%s: listed stale %v, marked lost %v, want %v", r.name, listed, marked, r.lost)
		}
	}
	if err := o.compute.Reconcile(t.Context(), discard()); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if phase, _ := hostPhase(t, o.pool, r.host); !r.lost && phase != string(compute.PhaseReady) {
			t.Errorf("%s is %s, want ready", r.name, phase)
		}
	}
}

func TestALostDatabaseHostEndsAfterItsOwnWaitUnlessItReopensItsSession(t *testing.T) {
	t.Parallel()
	for _, pass := range hostPasses() {
		t.Run(pass.name, func(t *testing.T) {
			t.Parallel()
			o, emulator, ec2 := reserveFleet(t)
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			size := compute.DatabaseSizes()[0]
			past := compute.DatabaseLostAfter + (compute.ServiceLostAfter-compute.DatabaseLostAfter)/2
			inGrace := compute.DatabaseLivenessTimeout + (compute.DatabaseLostAfter-compute.DatabaseLivenessTimeout)/2
			type row struct {
				name      string
				bound     bool
				silent    time.Duration
				reopens   bool
				want      compute.Phase
				host      compute.HostID
				db        managedDB
				container uuid.UUID
			}
			rows := []*row{
				{name: "a database's host silent past its wait", bound: true, silent: past, want: compute.PhaseTerminating},
				{name: "another host silent as long", silent: past, want: compute.PhaseReady},
				{name: "a database's host lost within its grace", bound: true, silent: inGrace, want: compute.PhaseReady},
				{name: "a database's host that reopened its session after reconcile read it", bound: true, silent: past, reopens: true, want: compute.PhaseReady},
			}
			for n, r := range rows {
				instance := "i-0000000000000c00" + string(rune('1'+n))
				if r.bound {
					r.db = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
					r.host = r.db.host(t, o, size, instance)
					r.container = r.db.running(t, o, dev, r.host)
				} else {
					r.host = cloudHost(t, o, compute.MarketOnDemand, instance)
				}
				ec2.Add(ec2fake.Instance{ID: instance, State: "running"}, r.host.String())
				silentFor(t, o, r.host, compute.HostLost, r.silent)
			}
			describe := emulator.Handler("DescribeInstances")
			emulator.On("DescribeInstances", func(call ec2fake.Call) ec2fake.Reply {
				for _, r := range rows {
					if !r.reopens {
						continue
					}
					if _, err := o.compute.OpenSession(t.Context(), r.host, compute.SessionOpen{
						BootID: "boot", Capacity: compute.Capacity{CPUMillis: size.CPUMillis, MemoryBytes: size.MemoryBytes}, DatabaseHost: true,
					}); err != nil {
						t.Errorf("%s: reopen its session: %v", r.name, err)
					}
				}
				return describe(call)
			})

			pass.run(t, o)
			for _, r := range rows {
				phase, failure := hostPhase(t, o.pool, r.host)
				if phase != string(r.want) {
					t.Errorf("%s is %s, want %s", r.name, phase, r.want)
				}
				if r.want == compute.PhaseTerminating && (failure == nil || *failure != string(compute.FailureServiceLost)) {
					t.Errorf("%s ended as %v, want lost", r.name, failure)
				}
				if r.bound && r.want == compute.PhaseReady {
					if state := dbtest.One[string](t, o.pool, "select state from containers where id = $1", r.container); state == "stopped" {
						t.Errorf("%s: its container was stopped", r.name)
					}
				}
			}
			db, container := rows[0].db, rows[0].container
			if state := dbtest.One[string](t, o.pool, "select state from containers where id = $1", container); state != "stopped" {
				t.Errorf("the ended host's container is %s, want stopped", state)
			}
			if n := databaseHosts(t, o, db); n != 0 {
				t.Fatalf("the database still has %d hosts, want room for its replacement", n)
			}
			next := db.pending(t, o, dev)
			if result := planCapacity(t, o); result.Requested != 1 {
				t.Fatalf("plan %+v, want the replacement requested", result)
			}
			if zone := dbtest.One[string](t, o.pool, "select h.availability_zone from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1", next); zone != "us-east-2a" {
				t.Fatalf("the replacement is in %s, want the volume's zone", zone)
			}
		})
	}
}

func TestAnAgentWhoseDatabaseRoleDiffersFromItsHostsEndsTheHost(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := compute.DatabaseSizes()[0]
	for n, c := range []struct {
		name         string
		bound, agent bool
	}{
		{"a database's host whose agent is not a database host", true, false},
		{"another host whose agent is a database host", false, true},
		{"a database's host whose agent is a database host", true, true},
		{"another host whose agent is not a database host", false, false},
	} {
		instance := "i-0000000000000b10" + string(rune('1'+n))
		var host compute.HostID
		if c.bound {
			host = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a").host(t, o, size, instance)
		} else {
			host = cloudHost(t, o, compute.MarketOnDemand, instance)
		}
		_, err := o.compute.OpenSession(t.Context(), host, compute.SessionOpen{
			BootID: "boot", Capacity: compute.Capacity{CPUMillis: size.CPUMillis, MemoryBytes: size.MemoryBytes}, DatabaseHost: c.agent,
		})
		phase, _ := hostPhase(t, o.pool, host)
		if c.bound == c.agent {
			if err != nil || phase != string(compute.PhaseReady) {
				t.Errorf("%s: session %v, host %s, want it open and ready", c.name, err, phase)
			}
			continue
		}
		if !errors.Is(err, compute.ErrHostRole) || phase != string(compute.PhaseTerminating) {
			t.Errorf("%s: session %v, host %s, want ErrHostRole and the host terminating", c.name, err, phase)
		}
		if _, err := o.compute.OpenSession(t.Context(), host, compute.SessionOpen{BootID: "boot", DatabaseHost: c.bound}); !errors.Is(err, compute.ErrUnknownHost) {
			t.Errorf("%s: a later session with the right role: %v, want the ended host refused", c.name, err)
		}
	}
}

func newInstance() string {
	return "i-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:17]
}

func (db managedDB) failedHost(t *testing.T, o owners, size compute.DatabaseSize, failure compute.Failure) compute.HostID {
	t.Helper()
	host := db.host(t, o, size, newInstance())
	dbtest.Exec(t, o.pool, "update hosts set phase = 'failed', failure = $2, state = 'retired', token_hash = null, phase_at = now() where id = $1",
		uuid.UUID(host), string(failure))
	return host
}

func TestADatabaseIsBoughtNoHostWhileItMustWait(t *testing.T) {
	t.Parallel()
	size := compute.DatabaseSizes()[0]
	starting := func(phase compute.Phase) func(*testing.T, owners, uuid.UUID, managedDB) {
		return func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			dbtest.Exec(t, o.pool, "update hosts set phase = $2, state = 'offline' where id = $1", uuid.UUID(db.host(t, o, size, newInstance())), string(phase))
		}
	}
	for _, c := range []struct {
		name      string
		fleet     compute.Fleet
		setup     func(t *testing.T, o owners, dev uuid.UUID, db managedDB)
		want      compute.CapacityWait
		requested int
	}{
		{name: "its host is provisioning", setup: starting(compute.PhaseProvisioning), want: compute.WaitProvisioning},
		{name: "its host is booting", setup: starting(compute.PhaseBooting), want: compute.WaitProvisioning},
		{name: "its last host never enrolled", setup: func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			db.failedHost(t, o, size, compute.FailureBootstrapTimedOut)
		}, want: compute.WaitCooldown},
		{name: "its last host's agent enrolled in the wrong role", setup: func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			_, err := o.compute.OpenSession(t.Context(), db.host(t, o, size, newInstance()), compute.SessionOpen{BootID: "boot"})
			if !errors.Is(err, compute.ErrHostRole) {
				t.Fatalf("session %v, want ErrHostRole", err)
			}
		}, want: compute.WaitCooldown},
		{name: "the backoff of its failed host has passed", setup: func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			host := db.failedHost(t, o, size, compute.FailureBootstrapTimedOut)
			f, failing := hostFailure(t, o, db.id)
			if !failing {
				t.Fatal("the database's failed host is not read as a failure")
			}
			dbtest.Exec(t, o.pool, "update hosts set phase_at = phase_at - make_interval(secs => $2) where id = $1",
				uuid.UUID(host), (f.RetryAt.Sub(f.FailedAt) + time.Second).Seconds())
		}, want: compute.WaitProvisioning, requested: 1},
		{name: "its last host ran its container before it was lost", setup: func(t *testing.T, o owners, dev uuid.UUID, db managedDB) {
			host := db.host(t, o, size, newInstance())
			dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stopped_at = now() where id = $1", db.running(t, o, dev, host))
			dbtest.Exec(t, o.pool, "update hosts set phase = 'failed', failure = 'service_lost', state = 'retired', token_hash = null where id = $1", uuid.UUID(host))
		}, want: compute.WaitProvisioning, requested: 1},
		{name: "its account holds its limit of database hosts", fleet: compute.Fleet{MaxDatabaseHosts: 1}, setup: func(t *testing.T, o owners, dev uuid.UUID, _ managedDB) {
			other := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
			other.running(t, o, dev, other.host(t, o, size, newInstance()))
		}, want: compute.WaitLimit},
		{name: "the region of the backup its volume restores from is cooling", setup: func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			dbtest.Exec(t, o.pool, `
update block_volumes set state = 'pending', region = 'us-west-1', zone = null
where id = (select block_volume_id from databases where id = $1)`, db.id)
			dbtest.Exec(t, o.pool, `
insert into capacity_cooldowns (connection_key, region, availability_zone_id, instance_type, market, until, cooled_for, reason, walk)
values ('platform', 'us-west-1', 'usw1-az3', $1, 'on_demand', now() + interval '1 day', interval '1 day', 'refused', gen_random_uuid())`, size.InstanceType)
		}, want: compute.WaitCooldown},
		{name: "it is deleted", setup: func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			dbtest.Exec(t, o.pool, "update databases set deleted_at = now() where id = $1", db.id)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(c.fleet))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			db := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
			c.setup(t, o, dev, db)
			container := db.pending(t, o, dev)

			if result := planCapacity(t, o); result.Requested != c.requested {
				t.Fatalf("plan %+v, want %d hosts requested", result, c.requested)
			}
			if got := capacityWait(t, o, container); got != string(c.want) {
				t.Fatalf("the database's container waits %q, want %q", got, c.want)
			}
		})
	}

	t.Run("its connected account's authorization lets storage keep no volume there", func(t *testing.T) {
		t.Parallel()
		o, _, customer := connectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		prod := newWorkspace(t, o.pool, "prod", alice)
		dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, prod)
		dbtest.Exec(t, o.pool, "update cloud_authorizations set capabilities = '{}' where connection_id = $1", conn.ID)
		container := newDatabase(t, o, prod, size.Name, "us-east-2", "us-east-2c").pending(t, o, prod)

		if result := planCapacity(t, o); result.Requested != 0 {
			t.Fatalf("plan %+v, want no host requested", result)
		}
		if got := capacityWait(t, o, container); got != string(compute.WaitNoOffer) {
			t.Fatalf("the database's container waits %q, want %q", got, compute.WaitNoOffer)
		}
	})
}

func TestADatabasesFailedLaunchesBackOffLongerEachTimeUpToACap(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := compute.DatabaseSizes()[0]
	backoff := func(failures int) time.Duration {
		t.Helper()
		db := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
		for range failures {
			db.failedHost(t, o, size, compute.FailureEnrollment)
		}
		f, _ := hostFailure(t, o, db.id)
		if f.Failure != compute.FailureEnrollment {
			t.Fatalf("the database's host failure reads %q, want %q", f.Failure, compute.FailureEnrollment)
		}
		return f.RetryAt.Sub(f.FailedAt)
	}
	healthy := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
	healthy.host(t, o, size, newInstance())
	if f, failing := hostFailure(t, o, healthy.id); failing {
		t.Fatalf("a database whose host is ready reads the failure %+v, want none", f)
	}
	once, thrice, often, oftener := backoff(1), backoff(3), backoff(30), backoff(40)
	if once <= 0 || thrice <= once || often < thrice || oftener != often {
		t.Fatalf("backoffs after 1, 3, 30 and 40 failures are %s, %s, %s and %s, want growth to a cap", once, thrice, often, oftener)
	}
}

func TestADatabaseHostItsContainerIsNotPlacedOnInTimeEndsAsFailed(t *testing.T) {
	t.Parallel()
	const window = time.Hour
	o := newOwners(t, fleetConfig(compute.Fleet{DatabasePlaceTimeout: window}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := compute.DatabaseSizes()[0]
	type row struct {
		name           string
		ready, pending time.Duration
		want           compute.Phase
		wait           compute.CapacityWait
		host           compute.HostID
		db             managedDB
		container      uuid.UUID
	}
	rows := []*row{
		{name: "a container pending inside the window", ready: 2 * window, pending: window / 2, want: compute.PhaseReady},
		{name: "a container pending past the window on a host ready inside it", ready: window / 2, pending: 2 * window, want: compute.PhaseReady},
		{name: "a container pending past the window", ready: 2 * window, pending: 2 * window, want: compute.PhaseTerminating, wait: compute.WaitDeferred},
	}
	for _, r := range rows {
		r.db = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
		r.host = r.db.host(t, o, size, newInstance())
		idleFor(t, o, r.host, r.ready)
		r.container = r.db.pending(t, o, dev)
		dbtest.Exec(t, o.pool, "update containers set created_at = now() - make_interval(secs => $2) where id = $1", r.container, r.pending.Seconds())
	}

	if result := planCapacity(t, o); result.Requested != 0 {
		t.Fatalf("plan %+v, want no host requested while each database has one", result)
	}
	for _, r := range rows {
		phase, failure := hostPhase(t, o.pool, r.host)
		if phase != string(r.want) || (r.want == compute.PhaseTerminating) != (failure != nil) {
			t.Errorf("the host with %s is %s (failure %v), want %s", r.name, phase, failure, r.want)
		}
		if got := capacityWait(t, o, r.container); got != string(r.wait) {
			t.Errorf("%s waits %q, want %q", r.name, got, r.wait)
		}
	}
	unplaced := rows[len(rows)-1]
	if _, failing := hostFailure(t, o, unplaced.db.id); !failing {
		t.Fatal("the database's start waits on no host failure, want the one of its failed host")
	}
	if result := planCapacity(t, o); result.Requested != 0 || capacityWait(t, o, unplaced.container) != string(compute.WaitCooldown) {
		t.Fatalf("plan %+v, want the database to wait out its host's failure", result)
	}
}

func TestADatabaseHostGivenAContainerWhileThePlannerDecidedToDrainItStays(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := compute.DatabaseSizes()[0]
	idle := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
	host := idle.host(t, o, size, newInstance())
	idleFor(t, o, host, 2*compute.DedicatedIdle)
	waiting := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
	waiting.pending(t, o, dev)
	spotPrices(t, o)
	settle(t, o)

	holdsTheBuy, err := o.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdsTheBuy.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := holdsTheBuy.Exec(t.Context(), `
insert into hosts (name, state, kind, provider, phase, cpu_millis, memory_bytes, market, database_id)
values ('h', 'offline', 'platform', 'aws', 'requested', 1000, 1 << 30, 'on_demand', $1)`, waiting.id); err != nil {
		t.Fatal(err)
	}
	planned := make(chan error, 1)
	go func() {
		_, err := o.compute.Plan(t.Context(), discard())
		planned <- err
	}()
	testkit.Eventually(t, "the planner waits to write the host it buys", func() bool {
		return dbtest.One[int](t, o.pool, `
select count(*)::int from pg_stat_activity
where datname = current_database() and wait_event_type = 'Lock' and query ilike '%insert into hosts%'`) > 0
	})
	idle.running(t, o, dev, host)
	if err := holdsTheBuy.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-planned; err != nil {
		t.Fatalf("plan: %v", err)
	}
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseReady) {
		t.Fatalf("the host given a container is %s, want ready", phase)
	}
	if n := databaseHosts(t, o, waiting); n != 1 {
		t.Fatalf("the waiting database has %d hosts, want the one the pass bought", n)
	}
}

func hostFailure(t *testing.T, o owners, database uuid.UUID) (compute.DatabaseHostFailure, bool) {
	t.Helper()
	failures, err := compute.DatabaseHostFailures(t.Context(), o.pool, []uuid.UUID{database})
	if err != nil {
		t.Fatal(err)
	}
	f, failing := failures[database]
	return f, failing
}
