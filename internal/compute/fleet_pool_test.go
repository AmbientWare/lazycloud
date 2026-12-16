package compute_test

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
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

func (db managedDB) size(t *testing.T, o owners) billing.DatabaseSize {
	t.Helper()
	size, _ := billing.DatabaseSizeNamed(dbtest.One[string](t, o.pool, "select spec -> 'pod' -> 'database' ->> 'size' from releases where id = $1", db.release))
	return size
}

func (db managedDB) pending(t *testing.T, o owners, workspace uuid.UUID) uuid.UUID {
	t.Helper()
	size := db.size(t, o)
	return pendingContainer(t, o.pool, workspace, db.release, int64(size.CPUMillis), size.MemoryBytes)
}

type nodePlacement struct {
	region, avoidZone string
}

type volumePlace struct {
	region, zone string
}

func (db managedDB) place(t *testing.T, o owners, at nodePlacement) {
	t.Helper()
	dbtest.Exec(t, o.pool, `
update databases set place_region = nullif($2, ''), avoid_zone = nullif($3, '') where id = $1`,
		db.id, at.region, at.avoidZone)
}

func (db managedDB) running(t *testing.T, o owners, workspace uuid.UUID, host compute.HostID) uuid.UUID {
	t.Helper()
	size := db.size(t, o)
	return dbtest.One[uuid.UUID](t, o.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
select $1, id, workload_id, 'ready', $3, 1, $4, $5, now(), now() from releases where id = $2 returning id`,
		workspace, db.release, uuid.UUID(host), int64(size.CPUMillis), size.MemoryBytes)
}

func smallestPoolType(t *testing.T, size billing.DatabaseSize) compute.CatalogType {
	t.Helper()
	types := compute.Catalog(true)
	slices.SortStableFunc(types, func(a, b compute.CatalogType) int { return int(a.VCPUs() - b.VCPUs()) })
	for _, typ := range types {
		if u := typ.Usable(0); u.CPUMillis >= size.CPUMillis && u.MemoryBytes >= size.MemoryBytes {
			return typ
		}
	}
	t.Fatalf("no pool type takes a %s database", size.Name)
	return compute.CatalogType{}
}

type poolAt struct {
	zone, zoneID string
}

var (
	east2a = poolAt{"us-east-2a", "use2-az1"}
	east2b = poolAt{"us-east-2b", "use2-az2"}
)

func poolHost(t *testing.T, o owners, typ compute.CatalogType, at poolAt, instance string) compute.HostID {
	t.Helper()
	usable := typ.Usable(0)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{
		Provider: compute.ProviderAWS, Market: compute.MarketOnDemand, Region: "us-east-2", Zone: at.zone, ZoneID: at.zoneID,
		InstanceID: instance, CPU: int64(usable.CPUMillis), Memory: usable.MemoryBytes,
	})
	dbtest.Exec(t, o.pool, "update hosts set database_pool = true, instance_type = $2 where id = $1", uuid.UUID(host), typ.Name)
	return host
}

func (db managedDB) host(t *testing.T, o owners, instance string) compute.HostID {
	t.Helper()
	return poolHost(t, o, smallestPoolType(t, db.size(t, o)), east2a, instance)
}

func newInstance() string {
	return "i-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:17]
}

func capacityHost(t *testing.T, o owners, container uuid.UUID) *uuid.UUID {
	t.Helper()
	return dbtest.One[*uuid.UUID](t, o.pool, "select capacity_host_id from containers where id = $1", container)
}

type boughtHost struct {
	kind, instanceType, market, region, zone string
	connection                               *uuid.UUID
	pool                                     bool
}

func boughtFor(t *testing.T, o owners, container uuid.UUID) boughtHost {
	t.Helper()
	var h boughtHost
	err := o.pool.QueryRow(t.Context(), `
select h.kind, h.instance_type, h.market, h.region, h.availability_zone, h.connection_id, h.database_pool
from containers c join hosts h on h.id = c.capacity_host_id
where c.id = $1 and h.reserve_mode is null`, container).Scan(&h.kind, &h.instanceType, &h.market, &h.region, &h.zone, &h.connection, &h.pool)
	if err != nil {
		t.Fatalf("the host bought for container %s: %v", container, err)
	}
	return h
}

func TestAPendingDatabaseBuysTheSmallestPoolTypeThatTakesItWhereItsVolumeIs(t *testing.T) {
	t.Parallel()
	for _, size := range billing.DatabaseSizes() {
		t.Run(size.Name+" in the platform account, once", func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			container := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2b").pending(t, o, dev)

			if result := planCapacity(t, o); result.Requested != 1 {
				t.Fatalf("plan %+v, want one host", result)
			}
			want := smallestPoolType(t, size)
			if h := boughtFor(t, o, container); h.kind != string(compute.KindPlatform) || h.instanceType != want.Name ||
				h.market != string(compute.MarketOnDemand) || h.zone != "us-east-2b" || !h.pool {
				t.Errorf("got %+v, want an on-demand platform pool host of %s in us-east-2b", h, want.Name)
			}
			if got := capacityWait(t, o, container); got != string(compute.WaitProvisioning) {
				t.Errorf("the container waits %q, want provisioning", got)
			}
			if result := planCapacity(t, o); result.Requested != 0 {
				t.Fatalf("a second pass requested %d more hosts", result.Requested)
			}
		})
	}

	t.Run("where its node's placement says until its volume has a place", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		size := billing.DatabaseSizes()[0]
		for _, r := range []struct {
			name   string
			volume volumePlace
			at     nodePlacement
			zone   string
		}{
			{name: "out of one zone", at: nodePlacement{region: "us-east-2", avoidZone: "us-east-2a"}, zone: "us-east-2b"},
			{name: "out of the other zone", at: nodePlacement{region: "us-east-2", avoidZone: "us-east-2b"}, zone: "us-east-2a"},
			{name: "whose volume is in the zone to avoid", volume: volumePlace{region: "us-east-2", zone: "us-east-2a"},
				at: nodePlacement{region: "us-east-2", avoidZone: "us-east-2a"}, zone: "us-east-2a"},
		} {
			db := newDatabase(t, o, dev, size.Name, r.volume.region, r.volume.zone)
			db.place(t, o, r.at)
			container := db.pending(t, o, dev)
			planCapacity(t, o)
			if h := boughtFor(t, o, container); h.region != "us-east-2" || h.zone != r.zone {
				t.Errorf("a database placed %s got a host in %s %s, want us-east-2 %s", r.name, h.region, h.zone, r.zone)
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
		size := billing.DatabaseSizes()[0]
		container := newDatabase(t, o, prod, size.Name, "us-east-2", "us-east-2c").pending(t, o, prod)

		if result := planCapacity(t, o); result.Requested != 1 {
			t.Fatalf("plan %+v, want one host", result)
		}
		h := boughtFor(t, o, container)
		if h.kind != string(compute.KindConnection) || h.connection == nil || *h.connection != conn.ID || !h.pool ||
			h.instanceType != smallestPoolType(t, size).Name || h.market != string(compute.MarketOnDemand) || h.zone != "us-east-2c" {
			t.Fatalf("got %+v, want an on-demand pool host of the connection in the customer's us-east-2c", h)
		}
	})
}

func TestDatabasesPackOntoTheFullestPoolHostThatTakesThem(t *testing.T) {
	t.Parallel()
	small := billing.DatabaseSizes()[0]
	runningOn := func(t *testing.T, o owners, dev uuid.UUID, host compute.HostID, n int) {
		t.Helper()
		for range n {
			newDatabase(t, o, dev, small.Name, "us-east-2", "us-east-2a").running(t, o, dev, host)
		}
	}
	pendingSmall := func(t *testing.T, o owners, dev uuid.UUID) uuid.UUID {
		t.Helper()
		return newDatabase(t, o, dev, small.Name, "us-east-2", "us-east-2a").pending(t, o, dev)
	}
	fits := func(typ compute.CatalogType) int {
		u := typ.Usable(0)
		return int(min(int64(u.CPUMillis/small.CPUMillis), u.MemoryBytes/small.MemoryBytes, int64(compute.BlockVolumeSlots)))
	}

	t.Run("the fullest host in the zone first, then the next fullest", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		typ := compute.Catalog(true)[0]
		for _, candidate := range compute.Catalog(true) {
			if fits(candidate) >= 4 && (fits(typ) < 4 || candidate.VCPUs() < typ.VCPUs()) {
				typ = candidate
			}
		}
		room := fits(typ)
		if room < 4 {
			t.Skip("no pool type takes four small databases")
		}
		fuller, emptier := poolHost(t, o, typ, east2a, newInstance()), poolHost(t, o, typ, east2a, newInstance())
		otherZone := poolHost(t, o, typ, east2b, newInstance())
		runningOn(t, o, dev, fuller, room-2)
		runningOn(t, o, dev, emptier, room-3)
		runningOn(t, o, dev, otherZone, room-1)
		var pending []uuid.UUID
		for range 4 {
			pending = append(pending, pendingSmall(t, o, dev))
		}

		if result := planCapacity(t, o); result.Requested != 0 {
			t.Fatalf("plan %+v, want nothing bought while hosts have room", result)
		}
		want := []compute.HostID{fuller, fuller, emptier, emptier}
		for n, c := range pending {
			if got := capacityHost(t, o, c); got == nil || *got != uuid.UUID(want[n]) {
				t.Errorf("pending database %d was packed onto %v, want %s", n, got, want[n])
			}
		}
	})

	t.Run("a host that booted but is not serving takes no new database", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		host := poolHost(t, o, smallestPoolType(t, small), east2a, newInstance())
		dbtest.Exec(t, o.pool, "update hosts set state = 'offline' where id = $1", uuid.UUID(host))
		container := pendingSmall(t, o, dev)

		if result := planCapacity(t, o); result.Requested != 1 {
			t.Fatalf("plan %+v, want a new host while the booted one is not serving", result)
		}
		if got := capacityHost(t, o, container); got == nil || *got == uuid.UUID(host) {
			t.Fatalf("the database was packed onto %v, want a new host", got)
		}
	})

	t.Run("containers packed onto a host but outside the planned batch keep its room and the host", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		typ := smallestPoolType(t, small)
		host := poolHost(t, o, typ, east2a, newInstance())
		idleFor(t, o, host, 2*compute.PoolIdle)
		container := pendingSmall(t, o, dev)
		dbtest.Exec(t, o.pool, "update containers set created_at = now() - interval '2 hours' where id = $1", container)
		elsewhere := newRelease(t, o.pool, dev, `{"placement": {"machine": "elsewhere"}}`)
		dbtest.Exec(t, o.pool, `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, created_at)
select $1, id, workload_id, 'pending', 1, 1000, 1 << 30, now() - interval '1 hour' from releases, generate_series(1, $3::int) where id = $2`,
			dev, elsewhere, compute.DemandBatch)
		for range fits(typ) {
			dbtest.Exec(t, o.pool, "update containers set capacity_host_id = $2 where id = $1", pendingSmall(t, o, dev), uuid.UUID(host))
		}

		if result := planCapacity(t, o); result.Requested != 1 {
			t.Fatalf("plan %+v, want a new host while the full one's containers are pending", result)
		}
		if got := capacityHost(t, o, container); got == nil || *got == uuid.UUID(host) {
			t.Fatalf("the database was packed onto %v, want a new host", got)
		}
		if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseReady) {
			t.Fatalf("the host its pending containers were packed onto is %s, want it kept ready", phase)
		}
	})

	planWithFullHost := func(t *testing.T, o owners, host compute.HostID) compute.PlanResult {
		t.Helper()
		dbtest.Exec(t, o.pool, "update hosts set last_seen_at = now() where id = $1", uuid.UUID(host))
		return planCapacity(t, o)
	}
	for name, takeSlot := range map[string]func(*testing.T, owners, uuid.UUID, managedDB, compute.HostID){
		"running databases": func(t *testing.T, o owners, dev uuid.UUID, db managedDB, host compute.HostID) {
			dbtest.Exec(t, o.pool, "update containers set cpu_millis = 1, memory_bytes = 1 where id = $1", db.running(t, o, dev, host))
		},
		"stopped databases whose volumes stay attached": func(t *testing.T, o owners, _ uuid.UUID, db managedDB, host compute.HostID) {
			dbtest.Exec(t, o.pool, `
update block_volumes set state = 'released', attach_host_id = $2
where id = (select block_volume_id from databases where id = $1)`, db.id, uuid.UUID(host))
		},
	} {
		t.Run("a host whose volume slots are taken by "+name+" takes no more", func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			types := compute.Catalog(true)
			typ := types[len(types)-1]
			host := poolHost(t, o, typ, east2a, newInstance())
			for range compute.BlockVolumeSlots {
				takeSlot(t, o, dev, newDatabase(t, o, dev, small.Name, "us-east-2", "us-east-2a"), host)
			}
			container := pendingSmall(t, o, dev)

			if result := planWithFullHost(t, o, host); result.Requested != 1 {
				t.Fatalf("plan %+v, want a new host for the database the host has no volume slot for", result)
			}
			if got := capacityHost(t, o, container); got == nil || *got == uuid.UUID(host) {
				t.Fatalf("the database was packed onto %v, want a new host", got)
			}
		})
	}

	for name, pendingOn := range map[string]func(*testing.T, owners, uuid.UUID, managedDB) uuid.UUID{
		"a database whose volume is attached to it": func(t *testing.T, o owners, dev uuid.UUID, attached managedDB) uuid.UUID {
			return attached.pending(t, o, dev)
		},
		"a database with no volume": func(t *testing.T, o owners, dev uuid.UUID, _ managedDB) uuid.UUID {
			cache := dbtest.NewDatabase(t, o.pool, dbtest.Database{
				Workspace: dev, Name: "cache-" + strings.ToLower(rand.Text()[:8]),
				Spec: apitypes.WorkloadSpec{
					Kind:      apitypes.WorkloadKindPod,
					Pod:       &apitypes.PodSpec{Kind: apitypes.PodKindDatabase, Database: &apitypes.PodDatabase{Engine: apitypes.Postgres, Size: small.Name}},
					Placement: &apitypes.Placement{Preemptible: new(false)},
				},
			})
			return managedDB{id: cache.ID, release: cache.Release}.pending(t, o, dev)
		},
	} {
		t.Run("a host whose volume slots are taken still takes "+name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			types := compute.Catalog(true)
			host := poolHost(t, o, types[len(types)-1], east2a, newInstance())
			var attached managedDB
			for range compute.BlockVolumeSlots {
				attached = newDatabase(t, o, dev, small.Name, "us-east-2", "us-east-2a")
				dbtest.Exec(t, o.pool, `
update block_volumes set state = 'released', attach_host_id = $2
where id = (select block_volume_id from databases where id = $1)`, attached.id, uuid.UUID(host))
			}
			container := pendingOn(t, o, dev, attached)

			if result := planWithFullHost(t, o, host); result.Requested != 0 {
				t.Fatalf("plan %+v, want nothing bought for a database that needs no new volume slot", result)
			}
			if got := capacityHost(t, o, container); got == nil || *got != uuid.UUID(host) {
				t.Fatalf("the database was packed onto %v, want %s", got, host)
			}
		})
	}

	t.Run("databases nothing takes buy hosts that later ones pack onto", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		per := fits(smallestPoolType(t, small))
		count := 2 * per
		for range count {
			pendingSmall(t, o, dev)
		}

		if result := planCapacity(t, o); result.Requested != 2 {
			t.Fatalf("plan %+v, want %d databases packed onto two hosts of %d each", result, count, per)
		}
	})
}

func TestOnlyDatabasesRunOnPoolHostsAndPoolTypesAreBoughtOnlyForThem(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	types := compute.Catalog(true)
	idle := poolHost(t, o, types[len(types)-1], east2a, newInstance())
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)

	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("plan %+v, want a host for the work the idle pool host has room for", result)
	}
	h := boughtFor(t, o, container)
	if typ, _ := compute.CatalogTypeNamed(h.instanceType); h.pool || typ.DatabasePool || typ.Architecture != "amd64" {
		t.Fatalf("work that is not a database got %+v, want an amd64 host outside the pool", h)
	}
	if got := capacityHost(t, o, container); got != nil && *got == uuid.UUID(idle) {
		t.Fatal("work that is not a database was given the pool host")
	}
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
	sizes := billing.DatabaseSizes()
	largest := sizes[len(sizes)-1]
	for range 3 {
		started := newDatabase(t, o, dev, largest.Name, "us-east-2", "us-east-2a")
		started.running(t, o, dev, started.host(t, o, ""))
	}
	waiting := newDatabase(t, o, dev, largest.Name, "us-east-2", "us-east-2a")
	container := waiting.pending(t, o, dev)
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
	if n := len(requested(t, o)) - requestedBefore; n != 1 || !boughtFor(t, o, container).pool {
		t.Fatalf("%d hosts requested, want only the waiting database's pool host", n)
	}
}

func TestAnEmptyPoolHostDrainsOnlyAfterItsWindow(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := billing.DatabaseSizes()[0]
	inside, past := compute.PoolIdle/2, 2*compute.PoolIdle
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
		{name: "past the window while a container runs", ready: past, running: true, want: compute.PhaseReady},
		{name: "past the window with a container packed onto it pending", ready: 2 * past, stopped: past, pending: true, want: compute.PhaseReady},
	}
	for _, r := range rows {
		r.database = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
		r.host = r.database.host(t, o, newInstance())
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
			dbtest.Exec(t, o.pool, "update containers set capacity_host_id = $2 where id = $1", r.waits, uuid.UUID(r.host))
		}
	}

	if result := planCapacity(t, o); result.Requested != 0 {
		t.Fatalf("plan %+v, want no host requested while hosts have room", result)
	}
	for _, r := range rows {
		if phase, _ := hostPhase(t, o.pool, r.host); phase != string(r.want) {
			t.Errorf("host %s is %s, want %s", r.name, phase, r.want)
		}
		if r.pending {
			if got := capacityHost(t, o, r.waits); got == nil || *got != uuid.UUID(r.host) {
				t.Errorf("host %s: the pending container waits for host %v, want the one it was packed onto", r.name, got)
			}
		}
	}
}

func TestPoolHostsCountInTheVCPUQuota(t *testing.T) {
	t.Parallel()
	size := billing.DatabaseSizes()[0]
	typ := smallestPoolType(t, size)
	class, _ := compute.QuotaClassOf(typ.Name)
	for _, c := range []struct {
		name     string
		held     bool
		database bool
	}{
		{"a database over the quota waits as quota", false, true},
		{"other work waits while a pool host holds the quota", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			room := int64(0)
			if c.held {
				held := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
				held.running(t, o, dev, held.host(t, o, newInstance()))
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

func TestAPoolHostLaunchesAsAnArm64DatabaseHost(t *testing.T) {
	t.Parallel()
	size := billing.DatabaseSizes()[0]
	typ := smallestPoolType(t, size)
	const setting = "--database-host"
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
		container := db.pending(t, o, workspace)
		if result := planCapacity(t, o); result.Requested != 1 {
			t.Fatalf("plan %+v, want one host", result)
		}
		return db, compute.HostID(*capacityHost(t, o, container))
	}

	t.Run("tagged for the pool, from the arm64 image, with the agent's database host setting, which no other host gets", func(t *testing.T) {
		t.Parallel()
		o, emulator, _ := launchFleet(t, compute.Fleet{})
		emulator.On("RunInstances", launched(t))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		_, bound := requestedFor(t, o, dev, "us-east-2", "us-east-2a", nodePlacement{})
		other := requestedHost(t, o, dev, `{"placement": {"preemptible": false}}`)
		if n := launch(t, o); n != 2 {
			t.Fatalf("launched %d, want 2", n)
		}
		calls := runsByToken(emulator)
		call := calls[bound.String()]
		if tags := ec2fake.InstanceTags(call.Form); tags["lazycloud:database-pool"] != "true" || tags["lazycloud:fleet"] != "lazycloud-test" {
			t.Errorf("instance tags %v, want the fleet and the pool", tags)
		}
		if call.Form.Get("InstanceType") != typ.Name || call.Form.Get("InstanceMarketOptions.MarketType") != "" ||
			call.Form.Get("SubnetId") != "subnet-east-a" || !strings.Contains(call.Form.Get("ImageId"), "arm64") {
			t.Errorf("launch %v, want an on-demand %s from the arm64 image in the volume's zone", call.Form, typ.Name)
		}
		data := userData(t, call)
		if !strings.Contains(data, setting) {
			t.Errorf("user data does not install the agent with %s:\n%s", setting, data)
		}
		plain := calls[other.String()]
		if strings.Contains(userData(t, plain), setting) || ec2fake.InstanceTags(plain.Form)["lazycloud:database-pool"] != "" ||
			strings.Contains(plain.Form.Get("ImageId"), "arm64") {
			t.Errorf("a host bought for other work launched as a pool host: %v", plain.Form)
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
		{name: "a refused launch with no volume yet moves to another zone of the same type", launched: 1},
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
			_, host := requestedFor(t, o, dev, c.region, c.zone, c.at)
			if n := launch(t, o); n != c.launched {
				t.Fatalf("launched %d, want %d", n, c.launched)
			}
			calls := emulator.Calls("RunInstances")
			if len(calls) != 1+c.launched {
				t.Fatalf("%d launches, want %d", len(calls), 1+c.launched)
			}
			for _, call := range calls {
				if call.Form.Get("InstanceType") != typ.Name || call.Form.Get("InstanceMarketOptions.MarketType") != "" {
					t.Errorf("launch %s, want an on-demand %s", pool(call), typ.Name)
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
		})
	}
}

func silentFor(t *testing.T, o owners, host compute.HostID, state compute.HostState, silent time.Duration) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update hosts set state = $2, last_seen_at = now() - make_interval(secs => $3) where id = $1",
		uuid.UUID(host), string(state), silent.Seconds())
}

func TestAPoolHostIsLostOnlyAfterItsLongerSilence(t *testing.T) {
	t.Parallel()
	o, _, ec2 := reserveFleet(t)
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := billing.DatabaseSizes()[0]
	dbtest.ServingServer(t, o.pool)
	oneServerRestart := compute.LivenessTimeout + (compute.DatabaseLivenessTimeout-compute.LivenessTimeout)/2
	type row struct {
		name   string
		pooled bool
		silent time.Duration
		lost   bool
		host   compute.HostID
	}
	rows := []*row{
		{name: "another host silent through one server's restart", silent: oneServerRestart, lost: true},
		{name: "a pool host silent through one server's restart", pooled: true, silent: oneServerRestart},
		{name: "a pool host silent past its timeout", pooled: true, silent: compute.DatabaseLivenessTimeout + compute.LivenessTimeout, lost: true},
	}
	for n, r := range rows {
		instance := "i-0000000000000c20" + string(rune('1'+n))
		if r.pooled {
			r.host = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a").host(t, o, instance)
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

func TestALostPoolHostEndsAfterItsOwnWaitUnlessItReopensItsSession(t *testing.T) {
	t.Parallel()
	for _, pass := range hostPasses() {
		t.Run(pass.name, func(t *testing.T) {
			t.Parallel()
			o, emulator, ec2 := reserveFleet(t)
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			size := billing.DatabaseSizes()[0]
			past := compute.DatabaseLostAfter + (compute.ServiceLostAfter-compute.DatabaseLostAfter)/2
			inGrace := compute.DatabaseLivenessTimeout + (compute.DatabaseLostAfter-compute.DatabaseLivenessTimeout)/2
			type row struct {
				name      string
				pooled    bool
				silent    time.Duration
				reopens   bool
				want      compute.Phase
				host      compute.HostID
				db        managedDB
				container uuid.UUID
			}
			rows := []*row{
				{name: "a pool host silent past its wait", pooled: true, silent: past, want: compute.PhaseTerminating},
				{name: "another host silent as long", silent: past, want: compute.PhaseReady},
				{name: "a pool host lost within its grace", pooled: true, silent: inGrace, want: compute.PhaseReady},
				{name: "a pool host that reopened its session after reconcile read it", pooled: true, silent: past, reopens: true, want: compute.PhaseReady},
			}
			for n, r := range rows {
				instance := "i-0000000000000c00" + string(rune('1'+n))
				if r.pooled {
					r.db = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
					r.host = r.db.host(t, o, instance)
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
				if r.pooled && r.want == compute.PhaseReady {
					if state := dbtest.One[string](t, o.pool, "select state from containers where id = $1", r.container); state == "stopped" {
						t.Errorf("%s: its container was stopped", r.name)
					}
				}
			}
			ended := rows[0]
			if state := dbtest.One[string](t, o.pool, "select state from containers where id = $1", ended.container); state != "stopped" {
				t.Errorf("the ended host's container is %s, want stopped", state)
			}
			next := ended.db.pending(t, o, dev)
			planCapacity(t, o)
			got := capacityHost(t, o, next)
			if got == nil || *got == uuid.UUID(ended.host) {
				t.Fatalf("the replacement waits for %v, want a live pool host", got)
			}
			if zone := dbtest.One[string](t, o.pool, "select availability_zone from hosts where id = $1", *got); zone != "us-east-2a" {
				t.Fatalf("the replacement is in %s, want the volume's zone", zone)
			}
		})
	}
}

func TestAnAgentWhoseDatabaseRoleDiffersFromItsHostsEndsTheHost(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := billing.DatabaseSizes()[0]
	for n, c := range []struct {
		name          string
		pooled, agent bool
	}{
		{"a pool host whose agent is not a database host", true, false},
		{"another host whose agent is a database host", false, true},
		{"a pool host whose agent is a database host", true, true},
		{"another host whose agent is not a database host", false, false},
	} {
		instance := "i-0000000000000b10" + string(rune('1'+n))
		var host compute.HostID
		if c.pooled {
			host = newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a").host(t, o, instance)
		} else {
			host = cloudHost(t, o, compute.MarketOnDemand, instance)
		}
		_, err := o.compute.OpenSession(t.Context(), host, compute.SessionOpen{
			BootID: "boot", Capacity: compute.Capacity{CPUMillis: size.CPUMillis, MemoryBytes: size.MemoryBytes}, DatabaseHost: c.agent,
		})
		phase, _ := hostPhase(t, o.pool, host)
		if c.pooled == c.agent {
			if err != nil || phase != string(compute.PhaseReady) {
				t.Errorf("%s: session %v, host %s, want it open and ready", c.name, err, phase)
			}
			continue
		}
		if !errors.Is(err, compute.ErrHostRole) || phase != string(compute.PhaseTerminating) {
			t.Errorf("%s: session %v, host %s, want ErrHostRole and the host terminating", c.name, err, phase)
		}
		if _, err := o.compute.OpenSession(t.Context(), host, compute.SessionOpen{BootID: "boot", DatabaseHost: c.pooled}); !errors.Is(err, compute.ErrUnknownHost) {
			t.Errorf("%s: a later session with the right role: %v, want the ended host refused", c.name, err)
		}
	}
}

func TestADatabaseIsBoughtNoHostWhileItMustWait(t *testing.T) {
	t.Parallel()
	size := billing.DatabaseSizes()[0]
	starting := func(phase compute.Phase) func(*testing.T, owners, uuid.UUID, managedDB) {
		return func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			dbtest.Exec(t, o.pool, "update hosts set phase = $2, state = 'offline' where id = $1", uuid.UUID(db.host(t, o, newInstance())), string(phase))
		}
	}
	for _, c := range []struct {
		name      string
		fleet     compute.Fleet
		setup     func(t *testing.T, o owners, dev uuid.UUID, db managedDB)
		want      compute.CapacityWait
		requested int
	}{
		{name: "a pool host with room is provisioning", setup: starting(compute.PhaseProvisioning), want: compute.WaitProvisioning},
		{name: "a pool host with room is booting", setup: starting(compute.PhaseBooting), want: compute.WaitProvisioning},
		{name: "its last host ran its container before it was lost", setup: func(t *testing.T, o owners, dev uuid.UUID, db managedDB) {
			host := db.host(t, o, newInstance())
			dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stopped_at = now() where id = $1", db.running(t, o, dev, host))
			dbtest.Exec(t, o.pool, "update hosts set phase = 'failed', failure = 'service_lost', state = 'retired', token_hash = null where id = $1", uuid.UUID(host))
		}, want: compute.WaitProvisioning, requested: 1},
		{name: "every pool type it fits failed to launch in its zone", setup: func(t *testing.T, o owners, _ uuid.UUID, _ managedDB) {
			for _, typ := range compute.Catalog(true) {
				failedPoolHost(t, o, typ, 0)
			}
		}, want: compute.WaitCooldown},
		{name: "the backoff of every failed launch has passed", setup: func(t *testing.T, o owners, _ uuid.UUID, _ managedDB) {
			for _, typ := range compute.Catalog(true) {
				failedPoolHost(t, o, typ, compute.LaunchBackoffMax+time.Second)
			}
		}, want: compute.WaitProvisioning, requested: 1},
		{name: "its account runs its limit of hosts", fleet: compute.Fleet{MaxHosts: 1}, setup: func(t *testing.T, o owners, dev uuid.UUID, _ managedDB) {
			other := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
			host := other.host(t, o, newInstance())
			room := smallestPoolType(t, size).Usable(0)
			for range min(int64(room.CPUMillis/size.CPUMillis), room.MemoryBytes/size.MemoryBytes) {
				other.running(t, o, dev, host)
			}
		}, want: compute.WaitLimit},
		{name: "the region of the backup its volume restores from is cooling", setup: func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			dbtest.Exec(t, o.pool, `
update block_volumes set state = 'pending', region = 'us-east-2', zone = null
where id = (select block_volume_id from databases where id = $1)`, db.id)
			for _, typ := range compute.Catalog(true) {
				for _, zone := range []string{"use2-az1", "use2-az2"} {
					dbtest.Exec(t, o.pool, `
insert into capacity_cooldowns (connection_key, region, availability_zone_id, instance_type, market, until, cooled_for, reason, walk)
values ('platform', 'us-east-2', $2, $1, 'on_demand', now() + interval '1 day', interval '1 day', 'refused', gen_random_uuid())`, typ.Name, zone)
				}
			}
		}, want: compute.WaitCooldown},
		{
			name:  "its region has no node image for a pool type",
			fleet: compute.Fleet{Images: &compute.NodeImages{CPU: map[string]string{"us-east-2": "ami-0baked"}}},
			setup: func(*testing.T, owners, uuid.UUID, managedDB) {}, want: compute.WaitNoOffer,
		},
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

func TestOneHostLimitCoversDatabasesAndOtherWorkAndDatabasesTakeItsRoomFirst(t *testing.T) {
	t.Parallel()
	size := billing.DatabaseSizes()[0]
	for _, c := range []struct {
		name         string
		limit        int
		setup        func(t *testing.T, o owners, dev uuid.UUID, db managedDB)
		database     bool
		wantDatabase compute.CapacityWait
		wantOther    compute.CapacityWait
	}{
		{name: "a running database's host takes the limit's only room", limit: 1, setup: func(t *testing.T, o owners, dev uuid.UUID, db managedDB) {
			db.running(t, o, dev, db.host(t, o, newInstance()))
		}, wantOther: compute.WaitLimit},
		{name: "both wait for the last room", limit: 1, database: true, wantDatabase: compute.WaitProvisioning, wantOther: compute.WaitLimit},
		{name: "both wait and there is room for both", limit: 2, database: true, wantDatabase: compute.WaitProvisioning, wantOther: compute.WaitProvisioning},
		{name: "other hosts take the limit", limit: 1, setup: func(t *testing.T, o owners, _ uuid.UUID, _ managedDB) {
			fleetHost(t, o, compute.PhaseTerminating, "m7i.large", newInstance())
		}, database: true, wantDatabase: compute.WaitLimit, wantOther: compute.WaitLimit},
		{name: "the database's lost host is still ending", limit: 1, setup: func(t *testing.T, o owners, _ uuid.UUID, db managedDB) {
			dbtest.Exec(t, o.pool, "update hosts set phase = 'terminating', state = 'offline' where id = $1", uuid.UUID(db.host(t, o, newInstance())))
		}, database: true, wantDatabase: compute.WaitProvisioning, wantOther: compute.WaitLimit},
		{name: "the database retries its failed launch later", limit: 1, setup: func(t *testing.T, o owners, _ uuid.UUID, _ managedDB) {
			for _, typ := range compute.Catalog(true) {
				failedPoolHost(t, o, typ, 0)
			}
		}, database: true, wantDatabase: compute.WaitCooldown, wantOther: compute.WaitLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{MaxHosts: c.limit}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			other := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 500, gib)
			db := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
			if c.setup != nil {
				c.setup(t, o, dev, db)
			}
			var waiting uuid.UUID
			if c.database {
				waiting = db.pending(t, o, dev)
			}

			planCapacity(t, o)
			if c.database {
				if got := capacityWait(t, o, waiting); got != string(c.wantDatabase) {
					t.Errorf("the database waits %q, want %q", got, c.wantDatabase)
				}
			}
			if got := capacityWait(t, o, other); got != string(c.wantOther) {
				t.Errorf("the other work waits %q, want %q", got, c.wantOther)
			}
		})
	}
}

const launchFailure = "no node image"

func failedPoolHost(t *testing.T, o owners, typ compute.CatalogType, ago time.Duration) {
	t.Helper()
	host := poolHost(t, o, typ, east2a, newInstance())
	dbtest.Exec(t, o.pool, `
update hosts set phase = 'failed', failure = 'unknown', phase_message = $3, state = 'retired',
    token_hash = null, phase_at = now() - make_interval(secs => $2) where id = $1`, uuid.UUID(host), ago.Seconds(), launchFailure)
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

func TestAFailedPoolLaunchBacksOffItsTypeAndZoneLongerEachTimeAndTheDatabaseSaysWhy(t *testing.T) {
	t.Parallel()
	size := billing.DatabaseSizes()[0]
	typ := smallestPoolType(t, size)

	t.Run("the failed type is not bought in that zone again while it backs off", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		failedPoolHost(t, o, typ, 0)
		container := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a").pending(t, o, dev)

		planCapacity(t, o)
		if h := boughtFor(t, o, container); h.instanceType == typ.Name && h.zone == "us-east-2a" {
			t.Fatalf("the database was bought %+v, the type and zone whose launch just failed", h)
		}
	})

	backoff := func(t *testing.T, failures int) time.Duration {
		t.Helper()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		db := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
		for range failures {
			for _, typ := range compute.Catalog(true) {
				failedPoolHost(t, o, typ, 0)
			}
		}
		container := db.pending(t, o, dev)
		if result := planCapacity(t, o); result.Requested != 0 {
			t.Fatalf("plan %+v, want no host bought while every launch backs off", result)
		}
		if got := capacityWait(t, o, container); got != string(compute.WaitCooldown) {
			t.Fatalf("the database's container waits %q, want %q", got, compute.WaitCooldown)
		}
		f, failing := hostFailure(t, o, db.id)
		if !failing || f.Failure != compute.FailureUnknown || f.Message != launchFailure {
			t.Fatalf("the database reads the failure %+v (%v), want the failed launch it waits out", f, failing)
		}
		return f.RetryAt.Sub(f.FailedAt)
	}
	once, thrice, often, oftener := backoff(t, 1), backoff(t, 3), backoff(t, 30), backoff(t, 40)
	if once <= 0 || thrice <= once || often < thrice || oftener != often || often != compute.LaunchBackoffMax {
		t.Fatalf("backoffs after 1, 3, 30 and 40 failures are %s, %s, %s and %s, want growth to a cap", once, thrice, often, oftener)
	}
}

func TestADatabasesIOMaxIsItsMemoryShareOfTheHostsBaselineTimesTheRatioUpToItsVolume(t *testing.T) {
	t.Parallel()
	const ratio = 4
	o := newOwners(t, fleetConfig(compute.Fleet{DatabaseIOOversubscription: ratio}))
	roomy := compute.IOLimit{IOPS: 1 << 40, BytesPerSecond: 1 << 50}
	tight := compute.IOLimit{IOPS: 3000, BytesPerSecond: 125 << 20}
	ioMax := func(typ compute.CatalogType, size billing.DatabaseSize, volume compute.IOLimit) compute.IOLimit {
		t.Helper()
		limit, known := o.compute.DatabaseIOMax(typ.Name, size.Name, volume)
		if !known {
			t.Fatalf("a %s node on %s has no io.max", size.Name, typ.Name)
		}
		return limit
	}
	for _, typ := range compute.Catalog(true) {
		var total compute.IOLimit
		usable := typ.Usable(0).MemoryBytes
		for _, size := range billing.DatabaseSizes() {
			limit := ioMax(typ, size, roomy)
			n := usable / size.MemoryBytes
			total = compute.IOLimit{IOPS: max(total.IOPS, n*limit.IOPS), BytesPerSecond: max(total.BytesPerSecond, n*limit.BytesPerSecond)}
			if capped := ioMax(typ, size, tight); capped.IOPS > tight.IOPS || capped.BytesPerSecond > tight.BytesPerSecond {
				t.Errorf("a %s node on %s gets %+v, above its volume's %+v", size.Name, typ.Name, capped, tight)
			}
		}
		if total.IOPS > ratio*typ.EBS.IOPS || total.BytesPerSecond > ratio*typ.EBS.BytesPerSecond || total.IOPS < typ.EBS.IOPS {
			t.Errorf("%s packed full allows %+v together, want between its baseline %+v and %d times it", typ.Name, total, typ.EBS, ratio)
		}
	}
}

func TestAnEmptyPoolHostNothingPackedOntoIsPlacedOnInTimeEndsAsFailed(t *testing.T) {
	t.Parallel()
	const window = time.Hour
	o := newOwners(t, fleetConfig(compute.Fleet{DatabasePlaceTimeout: window}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := billing.DatabaseSizes()[0]
	type row struct {
		name           string
		ready, pending time.Duration
		offline        bool
		want           compute.Phase
		host           compute.HostID
		container      uuid.UUID
	}
	rows := []*row{
		{name: "a container pending inside the window", ready: 2 * window, pending: window / 2, want: compute.PhaseReady},
		{name: "a container pending past the window on a host ready inside it", ready: window / 2, pending: 2 * window, want: compute.PhaseReady},
		{name: "a container pending past the window", ready: 2 * window, pending: 2 * window, want: compute.PhaseTerminating},
		{name: "a container pending past the window on a host not serving", ready: 2 * window, pending: 2 * window, offline: true,
			want: compute.PhaseTerminating},
	}
	for _, r := range rows {
		db := newDatabase(t, o, dev, size.Name, "us-east-2", "us-east-2a")
		r.host = db.host(t, o, newInstance())
		idleFor(t, o, r.host, r.ready)
		if r.offline {
			dbtest.Exec(t, o.pool, "update hosts set state = 'offline' where id = $1", uuid.UUID(r.host))
		}
		r.container = db.pending(t, o, dev)
		dbtest.Exec(t, o.pool, "update containers set created_at = now() - make_interval(secs => $2), capacity_host_id = $3 where id = $1",
			r.container, r.pending.Seconds(), uuid.UUID(r.host))
	}

	plan(t, o)
	for _, r := range rows {
		phase, failure := hostPhase(t, o.pool, r.host)
		if phase != string(r.want) || (r.want == compute.PhaseTerminating) != (failure != nil) {
			t.Errorf("the host with %s is %s (failure %v), want %s", r.name, phase, failure, r.want)
		}
		got := capacityHost(t, o, r.container)
		if r.want == compute.PhaseTerminating && (got == nil || *got == uuid.UUID(r.host)) {
			t.Errorf("%s waits for %v, want another host", r.name, got)
		}
		if r.want == compute.PhaseReady && (got == nil || *got != uuid.UUID(r.host)) {
			t.Errorf("%s waits for %v, want the host it was packed onto", r.name, got)
		}
	}
}

func newStandby(t *testing.T, o owners, workspace uuid.UUID, primary managedDB, zone string) managedDB {
	t.Helper()
	rows := dbtest.NewDatabase(t, o.pool, dbtest.Database{
		Workspace: workspace, Name: dbtest.One[string](t, o.pool, "select name from databases where id = $1", primary.id) + "_r1",
		Spec: apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindPod,
			Pod: &apitypes.PodSpec{
				Kind:     apitypes.PodKindDatabase,
				Database: &apitypes.PodDatabase{Engine: apitypes.Postgres, Size: primary.size(t, o).Name, Durable: true},
			},
			Placement: &apitypes.Placement{Preemptible: new(false)},
		},
		Volume: &dbtest.BlockVolume{Region: "us-east-2", Zone: zone, SizeGiB: 10}, ReplicaOf: &primary.id,
	})
	return managedDB{id: rows.ID, release: rows.Release}
}

func spotPoolHost(t *testing.T, o owners, typ compute.CatalogType, at poolAt) compute.HostID {
	t.Helper()
	host := poolHost(t, o, typ, at, newInstance())
	dbtest.Exec(t, o.pool, "update hosts set market = 'spot' where id = $1", uuid.UUID(host))
	return host
}

func reclaim(t *testing.T, o owners, host compute.HostID) {
	t.Helper()
	if err := o.compute.ReportInterruption(t.Context(), host, "spot", time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestAStandbyRunsOnSpotAndOnDemandOnlyWhileSpotCannotHostItAndAPrimaryNeverRunsOnSpot(t *testing.T) {
	t.Parallel()
	size := billing.DatabaseSizes()[0]
	typ := smallestPoolType(t, size)
	type nodes struct {
		dev              uuid.UUID
		primary, standby managedDB
	}
	spotRefuses := func(t *testing.T, o owners) {
		t.Helper()
		for _, typ := range compute.Catalog(true) {
			dbtest.Exec(t, o.pool, `
insert into capacity_cooldowns (connection_key, region, availability_zone_id, instance_type, market, until, cooled_for, reason, walk)
values ('platform', 'us-east-2', $2, $1, 'spot', now() + interval '1 day', interval '1 day', 'refused', gen_random_uuid())`, typ.Name, east2b.zoneID)
		}
	}
	reclaimed := func(times int) func(*testing.T, owners, nodes) *compute.HostID {
		return func(t *testing.T, o owners, _ nodes) *compute.HostID {
			for range times {
				reclaim(t, o, spotPoolHost(t, o, typ, east2b))
			}
			return nil
		}
	}
	for _, c := range []struct {
		name    string
		setup   func(t *testing.T, o owners, n nodes) *compute.HostID
		primary bool
		want    compute.Market
	}{
		{name: "a standby is bought a Spot host", want: compute.MarketSpot},
		{name: "a primary is bought an on-demand host", primary: true, want: compute.MarketOnDemand},
		{name: "a standby goes to a Spot host with room before an on-demand one", setup: func(t *testing.T, o owners, _ nodes) *compute.HostID {
			poolHost(t, o, typ, east2b, newInstance())
			return new(spotPoolHost(t, o, typ, east2b))
		}, want: compute.MarketSpot},
		{name: "a standby is bought a Spot host though an on-demand host has room", setup: func(t *testing.T, o owners, _ nodes) *compute.HostID {
			poolHost(t, o, typ, east2b, newInstance())
			return nil
		}, want: compute.MarketSpot},
		{name: "a primary is bought an on-demand host though a Spot host has room", setup: func(t *testing.T, o owners, _ nodes) *compute.HostID {
			spotPoolHost(t, o, typ, east2a)
			return nil
		}, primary: true, want: compute.MarketOnDemand},
		{name: "a standby is bought an on-demand host while Spot refuses capacity in its zone", setup: func(t *testing.T, o owners, _ nodes) *compute.HostID {
			spotRefuses(t, o)
			return nil
		}, want: compute.MarketOnDemand},
		{name: "a standby goes to an on-demand host with room while Spot refuses capacity in its zone", setup: func(t *testing.T, o owners, _ nodes) *compute.HostID {
			spotRefuses(t, o)
			return new(poolHost(t, o, typ, east2b, newInstance()))
		}, want: compute.MarketOnDemand},
		{name: "a standby is bought an on-demand host at once when its Spot launch just failed", setup: func(t *testing.T, o owners, _ nodes) *compute.HostID {
			dbtest.Exec(t, o.pool, `
update hosts set phase = 'failed', failure = 'unknown', phase_message = 'no Spot capacity', state = 'retired', token_hash = null, phase_at = now()
where id = $1`, uuid.UUID(spotPoolHost(t, o, typ, east2b)))
			return nil
		}, want: compute.MarketOnDemand},
		{name: "a standby is bought a Spot host while Spot took back fewer hosts than its limit", setup: reclaimed(compute.SpotReclaims - 1), want: compute.MarketSpot},
		{name: "a standby is bought an on-demand host while Spot keeps taking its hosts back", setup: reclaimed(compute.SpotReclaims), want: compute.MarketOnDemand},
		{name: "a standby is bought an on-demand host while its primary runs on Spot", setup: func(t *testing.T, o owners, n nodes) *compute.HostID {
			n.primary.running(t, o, n.dev, spotPoolHost(t, o, typ, east2a))
			return nil
		}, want: compute.MarketOnDemand},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			n := nodes{dev: newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))}
			n.primary = newDatabase(t, o, n.dev, size.Name, "us-east-2", east2a.zone)
			n.standby = newStandby(t, o, n.dev, n.primary, east2b.zone)
			var onto *compute.HostID
			if c.setup != nil {
				onto = c.setup(t, o, n)
			}
			node, zone := n.standby, east2b.zone
			if c.primary {
				node, zone = n.primary, east2a.zone
			}
			container := node.pending(t, o, n.dev)

			result := planCapacity(t, o)
			h := boughtFor(t, o, container)
			if h.market != string(c.want) || h.zone != zone || !h.pool || h.instanceType != typ.Name {
				t.Fatalf("the node was given %+v, want a %s pool host of %s in %s", h, c.want, typ.Name, zone)
			}
			if got := capacityHost(t, o, container); onto != nil && (result.Requested != 0 || *got != uuid.UUID(*onto)) {
				t.Fatalf("the node was given host %s with %d hosts requested, want the host with room %s", got, result.Requested, *onto)
			}
			if onto == nil && result.Requested != 1 {
				t.Fatalf("plan %+v, want one host bought for the node", result)
			}
		})
	}
}

func TestAStandbyOnDemandIsHeldRoomOnASpotHostOnlyWhereSpotCanHostIt(t *testing.T) {
	t.Parallel()
	size := billing.DatabaseSizes()[0]
	typ := smallestPoolType(t, size)
	for _, c := range []struct {
		name   string
		setup  func(t *testing.T, o owners) *compute.HostID
		bought int
	}{
		{name: "on a serving Spot host with room in its zone", setup: func(t *testing.T, o owners) *compute.HostID {
			spotPoolHost(t, o, typ, east2a)
			return new(spotPoolHost(t, o, typ, east2b))
		}},
		{name: "on none until the Spot host bought for it serves", bought: 1},
		{name: "on none, and no host is bought, while Spot refuses capacity in its zone", setup: func(t *testing.T, o owners) *compute.HostID {
			for _, typ := range compute.Catalog(true) {
				dbtest.Exec(t, o.pool, `
insert into capacity_cooldowns (connection_key, region, availability_zone_id, instance_type, market, until, cooled_for, reason, walk)
values ('platform', 'us-east-2', $2, $1, 'spot', now() + interval '1 day', interval '1 day', 'refused', gen_random_uuid())`, typ.Name, east2b.zoneID)
			}
			return nil
		}},
		{name: "on none, and no host is bought, while Spot keeps taking its hosts back", setup: func(t *testing.T, o owners) *compute.HostID {
			for range compute.SpotReclaims {
				reclaim(t, o, spotPoolHost(t, o, typ, east2b))
			}
			spotPoolHost(t, o, typ, east2b)
			return nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			primary := newDatabase(t, o, dev, size.Name, "us-east-2", east2a.zone)
			standby := newStandby(t, o, dev, primary, east2b.zone)
			serving := primary.running(t, o, dev, poolHost(t, o, typ, east2a, newInstance()))
			fellBack := standby.running(t, o, dev, poolHost(t, o, typ, east2b, newInstance()))
			var want *uuid.UUID
			if c.setup != nil {
				want = (*uuid.UUID)(c.setup(t, o))
			}
			room := func(container uuid.UUID) *uuid.UUID {
				return dbtest.One[*uuid.UUID](t, o.pool, "select spot_host_id from containers where id = $1", container)
			}

			spotPrices(t, o)
			plan(t, o)
			bought := dbtest.One[int](t, o.pool, "select count(*)::int from hosts where database_pool and phase = 'requested'")
			spot := dbtest.One[int](t, o.pool, "select count(*)::int from hosts where database_pool and phase = 'requested' and market = 'spot' and availability_zone = $1", east2b.zone)
			if got := room(fellBack); bought != c.bought || spot != c.bought || (got == nil) != (want == nil) || got != nil && *got != *want {
				t.Fatalf("the standby is held room on %v with %d pool hosts requested, %d of them on Spot in its zone; want %v and %d", got, bought, spot, want, c.bought)
			}
			if got := room(serving); got != nil {
				t.Fatalf("the primary is held room on Spot host %s, want none", got)
			}
		})
	}
}

func TestRoomHeldOnSpotForAStandbyThatDoesNotMoveIsReleasedUntilItsBackoffPassesAndItsHostGoes(t *testing.T) {
	t.Parallel()
	const window = time.Hour
	size := billing.DatabaseSizes()[0]
	typ := smallestPoolType(t, size)
	for _, c := range []struct {
		name string
		held time.Duration
		kept bool
	}{
		{name: "held inside the window", held: window / 2, kept: true},
		{name: "held past the window", held: window + time.Minute},
		{name: "held past the window and the backoff", held: window + compute.SpotReclaimWindow + time.Minute, kept: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOwners(t, fleetConfig(compute.Fleet{DatabasePlaceTimeout: window}))
			dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
			primary := newDatabase(t, o, dev, size.Name, "us-east-2", east2a.zone)
			standby := newStandby(t, o, dev, primary, east2b.zone)
			primary.running(t, o, dev, poolHost(t, o, typ, east2a, newInstance()))
			stuck := standby.running(t, o, dev, poolHost(t, o, typ, east2b, newInstance()))
			room := spotPoolHost(t, o, typ, east2b)
			idleFor(t, o, room, c.held+2*compute.PoolIdle)
			dbtest.Exec(t, o.pool, "update containers set spot_host_id = $2, spot_held_at = now() - make_interval(secs => $3) where id = $1",
				stuck, uuid.UUID(room), c.held.Seconds())

			spotPrices(t, o)
			plan(t, o)
			held := dbtest.One[*uuid.UUID](t, o.pool, "select spot_host_id from containers where id = $1", stuck)
			phase, _ := hostPhase(t, o.pool, room)
			bought := dbtest.One[int](t, o.pool, "select count(*)::int from hosts where database_pool and phase = 'requested'")
			if c.kept && (held == nil || *held != uuid.UUID(room) || phase != string(compute.PhaseReady)) {
				t.Fatalf("the standby is held room on %v and the Spot host is %s, want the room kept on the ready host", held, phase)
			}
			if !c.kept && (held != nil || phase != string(compute.PhaseDraining) || bought != 0) {
				t.Fatalf("the standby is held room on %v, the Spot host is %s and %d pool hosts were requested; want the room released, the host draining and none bought",
					held, phase, bought)
			}
		})
	}
}

func TestASpotInterruptionOfAStandbysHostRebuildsTheStandbyElsewhereAndLeavesThePrimaryRunning(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	size := billing.DatabaseSizes()[0]
	typ := smallestPoolType(t, size)
	primary := newDatabase(t, o, dev, size.Name, "us-east-2", east2a.zone)
	standby := newStandby(t, o, dev, primary, east2b.zone)
	serving := primary.running(t, o, dev, poolHost(t, o, typ, east2a, newInstance()))
	taken := spotPoolHost(t, o, typ, east2b)
	lost := standby.running(t, o, dev, taken)
	state := func(container uuid.UUID) string {
		return dbtest.One[string](t, o.pool, "select state from containers where id = $1", container)
	}

	reclaim(t, o, taken)
	if primary, standby := state(serving), state(lost); primary != "ready" || standby != "draining" {
		t.Fatalf("after the notice the primary's container is %s and the standby's %s, want the primary ready and the standby draining", primary, standby)
	}
	dbtest.Exec(t, o.pool, "update containers set state = 'stopped', stopped_at = now() where id = $1", lost)
	replacement := standby.pending(t, o, dev)
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("plan %+v, want one host for the standby's new container", result)
	}
	if h := boughtFor(t, o, replacement); *capacityHost(t, o, replacement) == uuid.UUID(taken) || h.zone != east2b.zone || !h.pool {
		t.Fatalf("the standby's new container was given %+v, want another pool host in its volume's zone", h)
	}
	if got := state(serving); got != "ready" {
		t.Fatalf("the primary's container is %s after its standby was rebuilt, want it ready", got)
	}
}
