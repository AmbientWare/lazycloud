package billing

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestContainersPriceTheirGPUPlacementAndMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	// Stopped now, as a stop sets it, so each pass's look-back finds it.
	stopped := time.Now().UTC().Truncate(time.Microsecond)
	base := stopped.Add(-10 * time.Minute)
	host := f.host(time.Now())
	// An image build reserves more memory than it bills.
	const memory = 4 * buildBilledMemoryBytes
	build := f.imageBuild(ws)
	for _, c := range []struct {
		owner  BillingOwner
		class  RateClass
		gpu    GPUType
		cards  int
		build  *uuid.UUID
		billed int64
	}{
		{OwnerPlatformFleet, ClassNonPreemptible, GPUT4, 1, nil, memory},
		{OwnerPlatformFleet, ClassPinned, noGPU, 0, nil, memory},
		{OwnerPlatformFleet, ClassDatabase, noGPU, 0, nil, memory},
		{OwnerPlatformFleet, ClassDatabaseStandby, noGPU, 0, nil, memory},
		{OwnerConnectedCloud, ClassDatabase, noGPU, 0, nil, memory},
		{OwnerConnectedCloud, ClassAuto, GPUA10G, 2, nil, memory},
		{OwnerSelfHosted, ClassAuto, GPUL40S, 1, nil, memory},
		{OwnerPlatformFleet, ClassAuto, noGPU, 0, &build, buildBilledMemoryBytes},
	} {
		spec := containerSpec{workspace: ws, host: host, release: &rel.id, build: c.build, ready: base, stopped: &stopped, cpuMillis: 2000, memoryBytes: memory}
		if c.build != nil {
			spec.release = nil
		}
		id := f.container(spec)
		dbtest.Exec(t, f.pool, "update containers set billing_owner = $2, rate_class = $3, gpu_type = $4, gpu_count = $5 where id = $1",
			id, string(c.owner), string(c.class), string(c.gpu), c.cards)
		f.meter()
		var got int64
		for _, e := range f.ledger(id) {
			got += e.cost
		}
		shape := Shape{Owner: c.owner, Class: c.class, GPU: c.gpu, GPUCount: c.cards, CPUMillis: 2000, MemoryBytes: c.billed}
		want := f.expected(base, shape, 10*time.Minute)
		if abs(got-want) > 4 || (want > 0 && got == 0) {
			t.Fatalf("%+v: cost %d, want %d", c, got, want)
		}
		if c.owner == OwnerSelfHosted && want != 0 {
			t.Fatalf("a joined machine priced %d", want)
		}
	}
	builds := apitypes.UsageCostCategoryImageBuild
	page, err := f.billing.Costs(t.Context(), owner, CostQuery{
		Start: base.Add(-time.Hour), End: stopped.Add(time.Hour), GroupBy: apitypes.UsageCostGroupTask, Category: &builds, Limit: 50,
	})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].ImageBuildId == nil || *page.Rows[0].ImageBuildId != build || page.Rows[0].ImageId == nil {
		t.Fatalf("image build rows %+v %v", page.Rows, err)
	}
	// A GPU container whose model placement never recorded is not priced
	// as free; it waits.
	unknown := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: base, stopped: &stopped, cpuMillis: 1000, memoryBytes: 1 << 30})
	dbtest.Exec(t, f.pool, "update containers set gpu_count = 1 where id = $1", unknown)
	if result := f.meter(); result.Failed != 1 || len(f.ledger(unknown)) != 0 {
		t.Fatalf("unknown GPU model: %+v", result)
	}
}

// A model the platform fleet does not offer is refused, with a typed error,
// for work only the fleet can serve, so it never waits for capacity the
// fleet will not buy; one offered model in the preference admits the work
// on that model alone. Work pinned to a joined machine, or in a connected
// account's workspace, runs any model.
func TestAdmitRefusesGPUModelsTheFleetDoesNotOffer(t *testing.T) {
	t.Parallel()
	offered := enabledGPUs()
	var soon GPUType
	for _, m := range GPUModels() {
		if !m.Enabled {
			soon = m.Type
		}
	}
	if len(offered) == 0 || soon == "" {
		t.Skipf("the fleet offers %v of %v; the rule needs an offered model and one not offered", offered, GPUModels())
	}
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	f.setAccount(owner, "payment_method_attached_at = now()")
	_, err := f.admit(Request{Workspace: ws, Cold: true, GPUs: 1, GPUModels: []GPUType{soon}})
	if apitypes.CodeOf(err) != apitypes.Unsupported {
		t.Fatalf("%s on the fleet: %v", soon, err)
	}
	grant, err := f.admit(Request{Workspace: ws, GPUs: 1, GPUModels: []GPUType{soon, offered[0]}})
	if err != nil || !slices.Equal(grant.GPUModels, offered[:1]) {
		t.Fatalf("%s then %s on the fleet: %+v %v", soon, offered[0], grant, err)
	}
	grant, err = f.admit(Request{Workspace: ws, GPUs: 1, GPUModels: []GPUType{GPUAny}})
	if err != nil || !slices.Equal(grant.GPUModels, offered) {
		t.Fatalf("any on the fleet: %+v %v", grant, err)
	}
	grant, err = f.admit(Request{Workspace: ws, Cold: true, GPUs: 1, GPUModels: []GPUType{soon}, Machine: true})
	if err != nil || !slices.Equal(grant.GPUModels, []GPUType{soon}) {
		t.Fatalf("%s on a joined machine: %+v %v", soon, grant, err)
	}
	dbtest.Exec(t, f.pool, `
with conn as (insert into cloud_connections (account_id, aws_account_id, phase) values ($1, '123456789012', 'ready') returning id)
update workspaces set connection_id = (select id from conn) where id = $2`, owner, ws)
	grant, err = f.admit(Request{Workspace: ws, Cold: true, GPUs: 1, GPUModels: []GPUType{soon}})
	if err != nil || !slices.Equal(grant.GPUModels, []GPUType{soon}) {
		t.Fatalf("%s in a connected account: %+v %v", soon, grant, err)
	}
}

func TestStorageIsMeteredAndShownOnTheUsagePage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	created := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	var volume, disk uuid.UUID
	if err := f.pool.QueryRow(t.Context(), "insert into volumes (workspace_id, name, size_bytes, created_at) values ($1, 'data', $2, $3) returning id",
		ws, int64(10<<30), created).Scan(&volume); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(t.Context(), "insert into disks (workspace_id, name, size_bytes, stored_bytes, created_at) values ($1, 'root', $2, $3, $4) returning id",
		ws, int64(100<<30), int64(5<<30), created).Scan(&disk); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, f.pool, `insert into artifacts (workspace_id, app_id, filename, content_type, size_bytes, state, retention_seconds, stored_at, expires_at)
		values ($1, $2, 'report.html', 'text/html', $3, 'stored', 86400, $4::timestamptz, $4::timestamptz + interval '1 day')`, ws, rel.app, int64(2<<30), created)
	f.meter()

	closed := time.Now().UTC().Truncate(MeteringPeriod)
	held := closed.Sub(created)
	card, err := f.billing.rates.cardAt(created)
	if err != nil {
		t.Fatal(err)
	}
	cost := func(kind string, id uuid.UUID) int64 {
		t.Helper()
		var total int64
		if err := f.pool.QueryRow(t.Context(), "select coalesce(sum(cost_nanos), 0) from ledger_entries where source_kind = $1 and source_id = $2", kind, id).Scan(&total); err != nil {
			t.Fatal(err)
		}
		return total
	}
	if got, want := cost(kindVolume, volume), storageCost(card.Platform.VolumeGiBMonth, 10<<30, held); abs(got-want) > 20 {
		t.Fatalf("volume cost %d, want about %d", got, want)
	}
	if got, want := cost(kindDisk, disk), storageCost(card.Disk.StoredGiBMonth, 5<<30, held); abs(got-want) > 20 {
		t.Fatalf("an unheld disk costs %d, want its stored bytes' %d", got, want)
	}
	if got, want := cost(kindArtifacts, rel.app), storageCost(card.Platform.VolumeGiBMonth, 2<<30, held); abs(got-want) > 20 {
		t.Fatalf("artifacts cost %d, want about %d", got, want)
	}
	// A repeated pass writes nothing more.
	before := len(f.ledger(volume))
	f.meter()
	if after := len(f.ledger(volume)); after != before {
		t.Fatalf("a repeated pass wrote %d entries", after-before)
	}

	start, end := created.Truncate(24*time.Hour), closed.Add(time.Hour)
	page, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: start, End: end, GroupBy: apitypes.UsageCostGroupApp, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]apitypes.UsageCostRow{}
	for _, r := range page.Rows {
		key := "app"
		switch {
		case r.Category != nil:
			key = string(*r.Category)
		case r.AppId == nil:
			key = "none"
		}
		rows[key] = r
	}
	if r := rows[string(apitypes.UsageCostCategoryDisk)]; r.DiskId == nil || *r.DiskId != disk || r.DiskName == nil || *r.DiskName != "root" ||
		len(r.Components) != 1 || r.Components[0].Component != apitypes.UsageCostComponentKindDisk {
		t.Fatalf("disk row %+v", r)
	}
	if r := rows[string(apitypes.UsageCostCategoryVolume)]; r.VolumeId == nil || *r.VolumeId != volume || r.VolumeName == nil || *r.VolumeName != "data" ||
		len(r.Components) != 1 || r.Components[0].Dimension != apitypes.BilledDimensionVolumeStorage {
		t.Fatalf("volume row %+v", r)
	}
	if r := rows["app"]; r.AppId == nil || *r.AppId != rel.app {
		t.Fatalf("app row with its artifacts %+v", r)
	}
	byWorkload, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: start, End: end, GroupBy: apitypes.UsageCostGroupWorkload, App: &rel.app, Limit: 50})
	if err != nil || len(byWorkload.Rows) != 1 || byWorkload.Rows[0].WorkloadName == nil {
		t.Fatalf("an app's artifacts by workload: %+v %v", byWorkload.Rows, err)
	}
	series, err := f.billing.CostSeries(t.Context(), owner, start, start.Add(48*time.Hour), apitypes.Day)
	if err != nil {
		t.Fatal(err)
	}
	dimensions := map[apitypes.BilledDimension]bool{}
	for _, i := range series.Intervals {
		for _, d := range i.Dimensions {
			dimensions[d.Dimension] = true
		}
	}
	if !dimensions[apitypes.BilledDimensionDisk] || !dimensions[apitypes.BilledDimensionVolumeStorage] || series.CostNanos != page.CostNanos {
		t.Fatalf("series dimensions %v, cost %d against the page's %d", dimensions, series.CostNanos, page.CostNanos)
	}

	type shown struct {
		name    string
		deleted bool
	}
	names := func() map[string]shown {
		t.Helper()
		page, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: start, End: end, GroupBy: apitypes.UsageCostGroupApp, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]shown{}
		add := func(key string, name *string, deleted *bool) {
			if name == nil || deleted == nil {
				t.Fatalf("%s is unnamed in %+v", key, page.Rows)
			}
			got[key] = shown{*name, *deleted}
		}
		for _, r := range page.Rows {
			add("workspace", r.WorkspaceName, r.WorkspaceDeleted)
			switch {
			case r.DiskId != nil:
				add("disk", r.DiskName, r.DiskDeleted)
			case r.VolumeId != nil:
				add("volume", r.VolumeName, r.VolumeDeleted)
			case r.AppId != nil:
				add("app", r.AppName, r.AppDeleted)
			}
		}
		return got
	}
	live := names()
	if len(live) != 4 || live["disk"] != (shown{"root", false}) || live["volume"] != (shown{"data", false}) {
		t.Fatalf("live names %+v", live)
	}
	dbtest.Exec(t, f.pool, "delete from workspaces where id = $1", ws)
	for key, was := range live {
		if got := names()[key]; got != (shown{was.name, true}) {
			t.Fatalf("%s shows %+v once its row went, want %q marked deleted", key, got, was.name)
		}
	}
}

func TestEgressIsPricedOncePerClosedQuarter(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	old := time.Now().UTC().Add(-time.Hour)
	for range 2 {
		if err := RecordEgress(t.Context(), f.pool, Egress{Workspace: ws, App: &rel.app, Workload: &rel.workload, Bytes: 1 << 30, At: old}); err != nil {
			t.Fatal(err)
		}
	}
	// The current quarter is still open to the edge.
	if err := RecordEgress(t.Context(), f.pool, Egress{Workspace: ws, Bytes: 1 << 30, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.meter()
	f.meter()
	var bytes, nanos int64
	var entries int
	if err := f.pool.QueryRow(t.Context(), "select count(*), coalesce(sum(egress_bytes), 0), coalesce(sum(egress_nanos), 0) from ledger_entries where source_kind = 'egress'").
		Scan(&entries, &bytes, &nanos); err != nil {
		t.Fatal(err)
	}
	card, err := f.billing.rates.cardAt(old)
	if err != nil {
		t.Fatal(err)
	}
	if entries != 1 || bytes != 2<<30 || nanos != 2*card.Platform.EgressGiB {
		t.Fatalf("%d egress entries of %d bytes costing %d, want one of 2 GiB costing %d", entries, bytes, nanos, 2*card.Platform.EgressGiB)
	}
	var pending int
	if err := f.pool.QueryRow(t.Context(), "select count(*) from egress_quarters").Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("%d open egress quarters, want the current one: %v", pending, err)
	}
}

func TestHostEgressCountsEachByteOnceAndOnlyOnThePlatformsFleet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(f.user())
	rel := f.release(ws)
	host, other := f.host(time.Now()), f.host(time.Now())
	fleet := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: time.Now(), cpuMillis: 1000, memoryBytes: 1 << 30})
	connected := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: time.Now(), cpuMillis: 1000, memoryBytes: 1 << 30})
	dbtest.Exec(t, f.pool, "update containers set billing_owner = 'connected_cloud' where id = $1", connected)
	first, later := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	count := func(container, counter uuid.UUID, bytes uint64) EgressCount {
		return EgressCount{Host: host, Container: container, Counter: counter, Bytes: bytes}
	}
	egress := NewHostEgress(f.pool, slog.New(slog.DiscardHandler))
	for _, step := range []struct {
		name   string
		counts []EgressCount
		want   int64
	}{
		{"a first total counts whole", []EgressCount{count(fleet, first, 100)}, 100},
		{"a repeated total adds nothing", []EgressCount{count(fleet, first, 100)}, 100},
		{"totals of one flush count once", []EgressCount{count(fleet, first, 200), count(fleet, first, 250)}, 250},
		{"a counter that starts again counts from zero", []EgressCount{count(fleet, later, 40)}, 290},
		{"an earlier counter's late total adds nothing", []EgressCount{count(fleet, first, 900)}, 290},
		{"another host's total adds nothing", []EgressCount{{Host: other, Container: fleet, Counter: later, Bytes: 900}}, 290},
		{"a connected account's container bills no egress", []EgressCount{count(connected, first, 500)}, 290},
	} {
		ctx, stop := context.WithCancel(t.Context())
		if !egress.Offer(step.counts) {
			t.Fatalf("%s: the counts were not queued", step.name)
		}
		stop()
		if err := egress.Run(ctx); err != nil {
			t.Fatal(err)
		}
		var got int64
		if err := f.pool.QueryRow(t.Context(), "select coalesce(sum(bytes), 0) from egress_quarters where workspace_id = $1 and app_id = $2 and workload_id = $3",
			ws, rel.app, rel.workload).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != step.want {
			t.Fatalf("%s: the workload's egress is %d bytes, want %d", step.name, got, step.want)
		}
	}
}

func TestHeldDisksPayForTheirSizeAndRetainedDataIsFree(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	host := f.host(time.Now())
	holder := f.container(containerSpec{workspace: ws, host: host, release: &rel.id, ready: time.Now(), cpuMillis: 1000, memoryBytes: 1 << 30})
	created := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	var disk uuid.UUID
	if err := f.pool.QueryRow(t.Context(), `insert into disks (workspace_id, name, size_bytes, stored_bytes, created_at, holder_container_id, lease_token)
		values ($1, 'root', $2, 0, $3, $4, 'lease') returning id`, ws, int64(100<<30), created, holder).Scan(&disk); err != nil {
		t.Fatal(err)
	}
	var volume uuid.UUID
	if err := f.pool.QueryRow(t.Context(), "insert into volumes (workspace_id, name, size_bytes, created_at) values ($1, 'data', $2, $3) returning id",
		ws, int64(10<<30), created).Scan(&volume); err != nil {
		t.Fatal(err)
	}
	f.account(owner)
	dbtest.Exec(t, f.pool, "insert into unfunded_periods (user_id) values ($1)", owner)
	f.meter()
	var attached, volumeCost int64
	if err := f.pool.QueryRow(t.Context(), "select coalesce(sum(attached_nanos), 0) from ledger_entries where source_id = $1", disk).Scan(&attached); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(t.Context(), "select coalesce(sum(cost_nanos), 0) from ledger_entries where source_id = $1", volume).Scan(&volumeCost); err != nil {
		t.Fatal(err)
	}
	if attached != 0 || volumeCost != 0 {
		t.Fatalf("during unfunded retention the disk cost %d attached and the volume %d", attached, volumeCost)
	}
	// With credit the held disk pays for its declared size.
	dbtest.Exec(t, f.pool, "delete from unfunded_periods")
	dbtest.Exec(t, f.pool, "delete from ledger_entries; delete from usage_cursors")
	f.meter()
	if err := f.pool.QueryRow(t.Context(), "select coalesce(sum(attached_nanos), 0) from ledger_entries where source_id = $1", disk).Scan(&attached); err != nil {
		t.Fatal(err)
	}
	card, err := f.billing.rates.cardAt(created)
	if err != nil {
		t.Fatal(err)
	}
	if want := storageCost(card.Disk.AttachedGiBMonth, 100<<30, time.Now().UTC().Truncate(MeteringPeriod).Sub(created)); abs(attached-want) > 20 {
		t.Fatalf("held disk attached cost %d, want about %d", attached, want)
	}
}

func TestSeatsBillOnlyTheQuartersTheyWereHeld(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rate := f.seatRate(time.Now().Add(-24 * time.Hour))
	owner, ws, members := f.seatAccount(2)
	quarter := func(seats int) int64 { return seatCost(rate, seats, MeteringPeriod) }

	f.meter()
	if got := f.seatCost(owner); got != 0 {
		t.Fatalf("seats cost %d before a quarter they were seen in closed", got)
	}
	billed := f.backdateSeatsAndMeter(owner, 2*MeteringPeriod) * quarter(2)
	if got := f.seatCost(owner); got != billed || billed == 0 {
		t.Fatalf("two seats cost %d, want %d", got, billed)
	}
	page, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: time.Now().Add(-24 * time.Hour), End: time.Now().Add(time.Hour), GroupBy: apitypes.UsageCostGroupApp, Limit: 50})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].WorkspaceId != nil || page.Rows[0].CostNanos != billed ||
		page.Rows[0].Category == nil || *page.Rows[0].Category != apitypes.UsageCostCategorySeats {
		t.Fatalf("the account's seat row %+v: %v", page.Rows, err)
	}
	scoped, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: page.Start, End: page.End, GroupBy: apitypes.UsageCostGroupApp, Workspace: &ws, Limit: 50})
	if err != nil || len(scoped.Rows) != 0 || scoped.CostNanos != 0 {
		t.Fatalf("seats in one workspace's costs %+v: %v", scoped, err)
	}

	f.setAccount(owner, "terms_version = $2", string(TermsFree))
	dbtest.Exec(t, f.pool, "update usage_cursors set billed_through = billed_through - interval '2 hours' where source_kind = 'seats'")
	f.meter()
	f.setAccount(owner, "terms_version = $2", string(TermsBusiness))
	f.meter()
	if got := f.seatCost(owner); got != billed {
		t.Fatalf("seats cost %d across time on a plan that sells none, want %d", got, billed)
	}

	dbtest.Exec(t, f.pool, "delete from workspace_members where user_id = $1", members[0])
	billed += f.backdateSeatsAndMeter(owner, MeteringPeriod) * quarter(1)
	if got := f.seatCost(owner); got != billed {
		t.Fatalf("one seat cost %d in all, want %d", got, billed)
	}
	dbtest.Exec(t, f.pool, "delete from workspace_members where user_id = $1", members[1])
	dbtest.Exec(t, f.pool, "update usage_cursors set billed_through = billed_through - interval '2 hours' where source_kind = 'seats'")
	f.meter()
	if got := f.seatCost(owner); got != billed {
		t.Fatalf("no seats cost %d in all, want %d", got, billed)
	}
}
