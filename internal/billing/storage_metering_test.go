package billing

import (
	"context"
	"log/slog"
	"maps"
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
	if err := f.pool.QueryRow(t.Context(), "insert into volumes (workspace_id, name, size_bytes, size_measured_at, created_at) values ($1, 'data', $2, now(), $3) returning id",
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

	closed := f.cursor(kindDisk, disk)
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
	if got, want := cost(kindVolume, volume), storageCost(card.Platform.VolumeGiBMonth, 10<<30, f.cursor(kindVolume, volume).Sub(created)); abs(got-want) > 20 {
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
	old := time.Now().UTC().Truncate(MeteringPeriod).Add(-time.Hour)
	sent := func(at time.Time) Egress {
		return Egress{Workspace: ws, App: rel.app, Workload: rel.workload, At: at}
	}
	if err := RecordEgress(t.Context(), f.pool, map[Egress]int64{
		sent(old): 1 << 30, sent(old.Add(time.Second)): 1 << 30, sent(time.Now()): 1 << 30,
	}); err != nil {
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

func TestAPodsAndASandboxsEgressIsPricedAndShownOnTheirCostRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	sent := time.Now().UTC().Add(-time.Hour)
	card, err := f.billing.rates.cardAt(sent)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		kind  string
		gib   float32
		nanos int64
	}
	byApp, byWorkload := map[uuid.UUID]row{}, map[uuid.UUID]row{}
	for n, kind := range []string{"pod", "sandbox"} {
		rel := f.release(ws)
		dbtest.Exec(t, f.pool, "update workloads set kind = $2 where id = $1", rel.workload, kind)
		gib := int64(n + 1)
		if err := RecordEgress(t.Context(), f.pool, map[Egress]int64{{Workspace: ws, App: rel.app, Workload: rel.workload, At: sent}: gib << 30}); err != nil {
			t.Fatal(err)
		}
		byApp[rel.app] = row{gib: float32(gib), nanos: gib * card.Platform.EgressGiB}
		byWorkload[rel.workload] = row{kind: kind, gib: float32(gib), nanos: gib * card.Platform.EgressGiB}
	}
	f.meter()
	shown := func(group apitypes.UsageCostGroup) map[uuid.UUID]row {
		t.Helper()
		page, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: sent.Add(-time.Hour), End: sent.Add(time.Hour), GroupBy: group, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		got := map[uuid.UUID]row{}
		for _, r := range page.Rows {
			if len(r.Components) != 1 || r.Components[0].Component != apitypes.UsageCostComponentKindEgress || r.Components[0].CostNanos != r.CostNanos {
				t.Fatalf("a cost row by %s is %+v; want egress alone", group, r)
			}
			id, egress := r.AppId, row{gib: r.Components[0].Quantity, nanos: r.CostNanos}
			if group != apitypes.UsageCostGroupApp {
				id, egress.kind = r.WorkloadId, *r.WorkloadKind
			}
			if network := r.Category != nil && *r.Category == apitypes.UsageCostCategoryNetwork; network != (group == apitypes.UsageCostGroupTask) {
				t.Fatalf("a cost row by %s is %+v; want egress marked network only when split by task, where no run owns it", group, r)
			}
			got[*id] = egress
		}
		return got
	}
	if got := shown(apitypes.UsageCostGroupApp); !maps.Equal(got, byApp) {
		t.Fatalf("costs by app show %+v; want each app's egress %+v", got, byApp)
	}
	if got := shown(apitypes.UsageCostGroupWorkload); !maps.Equal(got, byWorkload) {
		t.Fatalf("costs by workload show %+v; want each workload's egress %+v", got, byWorkload)
	}
	if got := shown(apitypes.UsageCostGroupTask); !maps.Equal(got, byWorkload) {
		t.Fatalf("costs by task show %+v; want each workload's egress %+v", got, byWorkload)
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

func TestStorageInAConnectedAccountIsTheAccountsOwn(t *testing.T) {
	t.Parallel()
	const gib = 10
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	d := f.database(ws, gib)
	created := f.aged(d)
	dbtest.Exec(t, f.pool, `
with conn as (insert into cloud_connections (account_id, aws_account_id, phase) values ($1, '123456789012', 'ready') returning id),
     moved as (update workspaces set connection_id = (select id from conn) where id = $2)
update block_volumes set connection_id = (select id from conn) where id = $3`, owner, ws, d.volume)
	holder := f.container(containerSpec{workspace: ws, host: f.host(time.Now()), release: &rel.id, ready: time.Now(), cpuMillis: 1000, memoryBytes: 1 << 30})
	sources := map[string]uuid.UUID{
		kindVolume: dbtest.One[uuid.UUID](t, f.pool, "insert into volumes (workspace_id, name, size_bytes, size_measured_at, created_at) values ($1, 'data', 1 << 30, $2, $2) returning id",
			ws, created),
		kindDisk: dbtest.One[uuid.UUID](t, f.pool, `insert into disks (workspace_id, name, size_bytes, stored_bytes, created_at, holder_container_id, lease_token)
			values ($1, 'root', 1 << 30, 1 << 29, $2, $3, 'lease') returning id`, ws, created, holder),
		kindDatabaseVolume: d.volume,
		kindDatabaseBackup: dbtest.One[uuid.UUID](t, f.pool, `
insert into block_volume_snapshots (workspace_id, connection_id, region, block_volume_id, database_id, database_name, engine, major_version, kind, state, taken_at, bytes)
select $1, connection_id, 'us-east-1', $2, $3, $4, 'postgres', 17, 'manual', 'ready', $5, $6 from workspaces where id = $1 returning id`,
			ws, d.volume, d.id, d.name, created, int64(gib<<30)*(databaseBackupDisksIncluded+1)),
		kindArtifacts: rel.app,
	}
	dbtest.Exec(t, f.pool, `insert into artifacts (workspace_id, app_id, filename, content_type, size_bytes, state, retention_seconds, stored_at, expires_at)
		values ($1, $2, 'report.html', 'text/html', 1 << 30, 'stored', 86400, $3::timestamptz, $3::timestamptz + interval '1 day')`, ws, rel.app, created)
	f.meter()
	for kind, id := range sources {
		var entries int
		var bytes, cost int64
		var owners []string
		if err := f.pool.QueryRow(t.Context(), `select count(*)::int, coalesce(min(stored_bytes + attached_bytes), 0)::bigint, coalesce(sum(cost_nanos), 0)::bigint,
			coalesce(array_agg(distinct billing_owner), '{}') from ledger_entries where source_kind = $1 and source_id = $2`, kind, id).Scan(&entries, &bytes, &cost, &owners); err != nil {
			t.Fatal(err)
		}
		platform := kind == kindArtifacts
		want := string(OwnerConnectedCloud)
		if platform {
			want = string(OwnerPlatformFleet)
		}
		if entries == 0 || bytes == 0 || (cost > 0) != platform || !slices.Equal(owners, []string{want}) {
			t.Fatalf("%s: %d entries of at least %d bytes cost %d billed to %v, want %s's bytes recorded and charged only on the platform's storage",
				kind, entries, bytes, cost, owners, want)
		}
	}
}

func TestStoredDataIsFreeExactlyThroughARetentionPeriod(t *testing.T) {
	t.Parallel()
	const diskSize, volumeSize = int64(100 << 30), int64(10 << 30)
	created := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	for _, c := range []struct {
		name       string
		start, end time.Duration
		open       bool
	}{
		{name: "funded"},
		{name: "unfunded throughout", start: -time.Minute, open: true},
		{name: "credit returned before the pass", start: 20*time.Minute + 7*time.Second, end: 40*time.Minute + 3*time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			owner := f.user()
			ws := f.workspace(owner)
			rel := f.release(ws)
			holder := f.container(containerSpec{workspace: ws, host: f.host(time.Now()), release: &rel.id, ready: time.Now(), cpuMillis: 1000, memoryBytes: 1 << 30})
			disk := dbtest.One[uuid.UUID](t, f.pool, `insert into disks (workspace_id, name, size_bytes, stored_bytes, created_at, holder_container_id, lease_token)
				values ($1, 'root', $2, 0, $3, $4, 'lease') returning id`, ws, diskSize, created, holder)
			volume := dbtest.One[uuid.UUID](t, f.pool, "insert into volumes (workspace_id, name, size_bytes, size_measured_at, created_at) values ($1, 'data', $2, $3, $3) returning id",
				ws, volumeSize, created)
			f.account(owner)
			period := span{created.Add(c.start), created.Add(c.end)}
			switch {
			case c.open:
				period.end = time.Now().Add(time.Hour)
				dbtest.Exec(t, f.pool, "insert into unfunded_periods (user_id, started_at) values ($1, $2)", owner, period.start)
			case c.start != 0:
				dbtest.Exec(t, f.pool, "insert into unfunded_periods (user_id, started_at, ended_at) values ($1, $2, $3)", owner, period.start, period.end)
			}
			f.meter()
			card, err := f.billing.rates.cardAt(created)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []struct {
				id    uuid.UUID
				bytes int64
				rate  int64
			}{{disk, diskSize, card.Disk.AttachedGiBMonth}, {volume, volumeSize, card.Platform.VolumeGiBMonth}} {
				rows, err := f.pool.Query(t.Context(), "select started_at, ended_at, storage_nanos + attached_nanos from ledger_entries where source_id = $1 order by started_at", s.id)
				if err != nil {
					t.Fatal(err)
				}
				var entries []ledgerRow
				for rows.Next() {
					var e ledgerRow
					if err := rows.Scan(&e.start, &e.end, &e.cost); err != nil {
						t.Fatal(err)
					}
					entries = append(entries, e)
				}
				if err := rows.Err(); err != nil || len(entries) == 0 || !entries[0].start.Equal(created) {
					t.Fatalf("entries %+v, %v, want them from %s", entries, err, created)
				}
				for _, e := range entries {
					free := !e.start.Before(period.start) && e.start.Before(period.end)
					want := storageCost(s.rate, s.bytes, e.end.Sub(e.start))
					if free {
						want = 0
					}
					straddles := (e.start.Before(period.start) && e.end.After(period.start)) || (e.start.Before(period.end) && e.end.After(period.end))
					if e.cost != want || straddles {
						t.Fatalf("the entry %s to %s costs %d, want %d for retention from %s to %s", e.start, e.end, e.cost, want, period.start, period.end)
					}
				}
			}
		})
	}
}

func TestADiskPaysForItsSizeOnlyWhileAContainerHoldsIt(t *testing.T) {
	t.Parallel()
	const size, stored = int64(1 << 30), int64(100 << 20)
	for _, c := range []struct{ name, letGo string }{
		{"released", "update disks set released_at = now() where id = $1"},
		{"its container stopped", "update containers set state = 'stopped', stopped_at = now(), stop_reason = 'stopped' where id = (select holder_container_id from disks where id = $1)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ws := f.workspace(f.user())
			rel := f.release(ws)
			holder := f.container(containerSpec{workspace: ws, host: f.host(time.Now()), release: &rel.id, ready: time.Now(), cpuMillis: 1000, memoryBytes: 1 << 30})
			created := time.Now().UTC().Truncate(MeteringPeriod).Add(-6*time.Hour + 10*time.Minute + 23*time.Second)
			disk := dbtest.One[uuid.UUID](t, f.pool, `insert into disks (workspace_id, name, size_bytes, stored_bytes, created_at, holder_container_id, lease_token)
				values ($1, 'scratch', $2, $3, $4, $5, 'lease') returning id`, ws, size, stored, created, holder)
			card, err := f.billing.rates.cardAt(created)
			if err != nil {
				t.Fatal(err)
			}
			attached := func() []stretch {
				t.Helper()
				return f.stretches(kindDisk, disk, "attached_bytes", func(held int64, d time.Duration) int64 {
					return storageCost(card.Disk.StoredGiBMonth, stored, d) + storageCost(card.Disk.AttachedGiBMonth, held, d)
				})
			}
			f.meter()
			held := f.cursor(kindDisk, disk)
			if got, want := attached(), []stretch{{created, held, size}}; !sameStretches(got, want) {
				t.Fatalf("held, the disk billed %+v, want %+v", got, want)
			}
			dbtest.Exec(t, f.pool, c.letGo, disk)
			f.meter()
			free := f.cursor(kindDisk, disk)
			if got, want := attached(), []stretch{{created, free, size}}; !sameStretches(got, want) || !free.After(held) {
				t.Fatalf("the pass that saw the hold end left the disk's cursor at %s after %s and billed %+v, want its size billed up to that pass", free, held, got)
			}
			created, free = created.Add(-2*time.Hour), f.elapse(kindDisk, disk, 2*time.Hour)
			f.meter()
			if got, want := attached(), []stretch{{created, free, size}, {free, f.cursor(kindDisk, disk), 0}}; !sameStretches(got, want) {
				t.Fatalf("after its hold ended the disk billed %+v, want %+v", got, want)
			}
		})
	}
}

func TestAVolumeBillsEachMeasuredSizeFromWhenItWasMeasured(t *testing.T) {
	t.Parallel()
	const was, grown = int64(10 << 30), int64(100663296 + 10<<30)
	f := newFixture(t)
	ws := f.workspace(f.user())
	created := time.Now().UTC().Truncate(MeteringPeriod).Add(-(2*MeteringPeriod + 4*time.Minute + 12*time.Second + 113391*time.Microsecond))
	volume := dbtest.One[uuid.UUID](t, f.pool, `insert into volumes (workspace_id, name, size_bytes, size_measured_at, created_at)
		values ($1, 'data', $2, $3, $3) returning id`, ws, was, created)
	card, err := f.billing.rates.cardAt(created)
	if err != nil {
		t.Fatal(err)
	}
	stored := func() []stretch {
		t.Helper()
		return f.stretches(kindVolume, volume, "stored_bytes", func(held int64, d time.Duration) int64 {
			return storageCost(card.Platform.VolumeGiBMonth, held, d)
		})
	}
	f.meter()
	closed := dbtest.One[time.Time](t, f.pool, "select stopped_since from metering_state").Truncate(MeteringPeriod)
	if got, want := stored(), []stretch{{created, closed, was}}; !sameStretches(got, want) {
		t.Fatalf("billed %+v, want %+v: every closed quarter-hour at the size last measured", got, want)
	}
	created, closed = created.Add(-time.Hour), f.elapse(kindVolume, volume, time.Hour)
	measured := closed.Add(10*time.Minute + 3*time.Second)
	dbtest.Exec(t, f.pool, "update volumes set size_bytes = $2, size_measured_at = $3, created_at = $4 where id = $1", volume, grown, measured, created)
	f.meter()
	if got, want := stored(), []stretch{{created, measured, was}, {measured, f.cursor(kindVolume, volume), grown}}; !sameStretches(got, want) {
		t.Fatalf("billed %+v, want %+v", got, want)
	}
}

func TestACursorThatDoesNotSayWhatItHeldBillsOnAndIsRewritten(t *testing.T) {
	t.Parallel()
	at := time.Now().UTC().Truncate(MeteringPeriod).Add(-2 * time.Hour)
	held := func(f *fixture, kind string, id uuid.UUID) int64 {
		return dbtest.One[int64](t, f.pool, "select coalesce(held, -1) from usage_cursors where source_kind = $1 and source_id = $2", kind, id)
	}
	t.Run("seats", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		rate := f.seatRate(at.Add(-24 * time.Hour))
		owner, _, _ := f.seatAccount(2)
		none := f.user()
		f.account(none)
		dbtest.Exec(t, f.pool, "insert into usage_cursors (source_kind, source_id, billed_through) values ('seats', $1, $3), ('seats', $2, $3)", owner, none, at)
		f.meter()
		got := f.stretches(kindSeats, owner, "seats", func(seats int64, d time.Duration) int64 { return seatCost(rate, int(seats), d) })
		want, on := []stretch{{at, f.cursor(kindSeats, owner), 2}}, held(f, kindSeats, owner)
		if !sameStretches(got, want) || !want[0].to.After(at) || on != 2 {
			t.Fatalf("two seats billed %+v with %d on the cursor, want %+v and 2", got, on, want)
		}
		if on := held(f, kindSeats, none); on != 0 || len(f.stretches(kindSeats, none, "seats", nil)) != 0 {
			t.Fatalf("an account with no seats has %d on its cursor, want 0 and nothing billed", on)
		}
	})
	t.Run("disk", func(t *testing.T) {
		t.Parallel()
		const size = int64(1 << 30)
		f := newFixture(t)
		ws := f.workspace(f.user())
		rel := f.release(ws)
		holder := f.container(containerSpec{workspace: ws, host: f.host(time.Now()), release: &rel.id, ready: time.Now(), cpuMillis: 1000, memoryBytes: 1 << 30})
		disk := dbtest.One[uuid.UUID](t, f.pool, `insert into disks (workspace_id, name, size_bytes, stored_bytes, created_at, holder_container_id, lease_token)
			values ($1, 'scratch', $2, 0, $3, $4, 'lease') returning id`, ws, size, at.Add(-time.Hour), holder)
		dbtest.Exec(t, f.pool, "insert into usage_cursors (source_kind, source_id, billed_through) values ('disk', $1, $2)", disk, time.Now().UTC().Truncate(MeteringPeriod))
		f.meter()
		if on := held(f, kindDisk, disk); on != size {
			t.Fatalf("a held disk has %d on its cursor after a pass, want its %d bytes", on, size)
		}
	})
}

func TestADeletedSourceBillsToItsEndBeforeItsRowMayGo(t *testing.T) {
	t.Parallel()
	const bytes = int64(100663296)
	created := time.Now().UTC().Truncate(MeteringPeriod).Add(-(49*time.Minute + 12*time.Second))
	for _, c := range []struct {
		name, kind     string
		insert, delete string
	}{
		{"volume", kindVolume,
			"insert into volumes (workspace_id, name, size_bytes, size_measured_at, created_at) values ($1, 'data', $3, now(), $2) returning id",
			"update volumes set state = 'deleting', deleted_at = now() where id = $1 returning deleted_at"},
		{"disk", kindDisk,
			"insert into disks (workspace_id, name, size_bytes, stored_bytes, created_at) values ($1, 'scratch', 1 << 30, $3, $2) returning id",
			"update disks set state = 'deleting', deleted_at = now() where id = $1 returning deleted_at"},
		{"backup", kindDatabaseBackup,
			`insert into block_volume_snapshots (workspace_id, region, database_id, database_name, engine, major_version, kind, state, taken_at, bytes, data_bytes)
			 select $1, 'us-east-1', d.id, d.name, 'postgres', 17, 'manual', 'ready', $2, 1 << 34, $3 from databases d where d.workspace_id = $1 returning id`,
			"update block_volume_snapshots set state = 'deleting', expires_at = now() where id = $1 returning expires_at"},
	} {
		for _, seen := range []bool{true, false} {
			name := c.name
			if !seen {
				name += " no pass saw"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				ws := f.workspace(f.user())
				gone := f.database(ws, 1)
				dbtest.Exec(t, f.pool, "update databases set deleted_at = now() where id = $1", gone.id)
				id := dbtest.One[uuid.UUID](t, f.pool, c.insert, ws, created, bytes)
				card, err := f.billing.rates.cardAt(created)
				if err != nil {
					t.Fatal(err)
				}
				rate := card.Platform.VolumeGiBMonth
				if c.kind == kindDisk {
					rate = card.Disk.StoredGiBMonth
				}
				if seen {
					f.meter()
				}
				ended := dbtest.One[time.Time](t, f.pool, c.delete, id)
				if f.closed(c.kind, id) {
					t.Fatal("billing lets the row go before its last entry is written")
				}
				f.meter()
				got := f.stretches(c.kind, id, "stored_bytes", func(held int64, d time.Duration) int64 { return storageCost(rate, held, d) })
				if want := []stretch{{created, ended, bytes}}; !sameStretches(got, want) {
					t.Fatalf("billed %+v, want %+v", got, want)
				}
				if !f.closed(c.kind, id) {
					t.Fatal("billing keeps the row after its last entry is written")
				}
			})
		}
	}
}

func TestSeatsBillTheTimeTheyAreHeld(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rate := f.seatRate(time.Now().Add(-24 * time.Hour))
	owner, ws, members := f.seatAccount(2)
	var want []stretch
	pass := func(what string, d time.Duration, held int64) {
		t.Helper()
		for n := range want {
			want[n].from, want[n].to = want[n].from.Add(-d), want[n].to.Add(-d)
		}
		from := f.elapse(kindSeats, owner, d)
		f.meter()
		if to := f.cursor(kindSeats, owner); held > 0 && to.After(from) {
			if n := len(want) - 1; n >= 0 && want[n].held == held && want[n].to.Equal(from) {
				want[n].to = to
			} else {
				want = append(want, stretch{from, to, held})
			}
		}
		got := f.stretches(kindSeats, owner, "seats", func(seats int64, d time.Duration) int64 { return seatCost(rate, int(seats), d) })
		if !sameStretches(got, want) {
			t.Fatalf("%s: seats billed %+v, want %+v", what, got, want)
		}
	}

	before := f.now()
	f.meter()
	if taken := f.cursor(kindSeats, owner); taken.Before(before) {
		t.Fatalf("seats first seen after %s bill from %s", before, taken)
	}
	pass("two seats", 2*MeteringPeriod, 2)
	page, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: time.Now().Add(-24 * time.Hour), End: time.Now().Add(time.Hour), GroupBy: apitypes.UsageCostGroupApp, Limit: 50})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].WorkspaceId != nil || page.Rows[0].CostNanos == 0 ||
		page.Rows[0].Category == nil || *page.Rows[0].Category != apitypes.UsageCostCategorySeats {
		t.Fatalf("the account's seat row %+v: %v", page.Rows, err)
	}
	scoped, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: page.Start, End: page.End, GroupBy: apitypes.UsageCostGroupApp, Workspace: &ws, Limit: 50})
	if err != nil || len(scoped.Rows) != 0 || scoped.CostNanos != 0 {
		t.Fatalf("seats in one workspace's costs %+v: %v", scoped, err)
	}

	dbtest.Exec(t, f.pool, "delete from workspace_members where user_id = $1", members[0])
	pass("two seats until one is seen dropped", MeteringPeriod, 2)
	pass("one seat", MeteringPeriod, 1)
	f.setAccount(owner, "terms_version = $2", string(TermsFree))
	pass("one seat until the plan is seen to sell none", MeteringPeriod, 1)
	pass("a plan that sells no seats", 2*time.Hour, 0)
	f.setAccount(owner, "terms_version = $2", string(TermsBusiness))
	pass("a seat taken again starts at the pass that sees it", 0, 0)
	pass("one seat again", 2*MeteringPeriod, 1)
	dbtest.Exec(t, f.pool, "delete from workspace_members where user_id = $1", members[1])
	pass("one seat until it is seen dropped", MeteringPeriod, 1)
	pass("no seats", 2*time.Hour, 0)
}
