package billing

import (
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

type testDatabase struct {
	name                          string
	id, workload, release, volume uuid.UUID
}

func (f *fixture) database(workspace uuid.UUID, gib int) testDatabase {
	f.t.Helper()
	return f.databaseNode(workspace, "main"+strconv.FormatInt(names.Add(1), 10), nil, gib)
}

func (f *fixture) replica(workspace uuid.UUID, of testDatabase, gib int) testDatabase {
	f.t.Helper()
	return f.databaseNode(workspace, of.name+"_r1", &of.id, gib)
}

func (f *fixture) databaseNode(workspace uuid.UUID, name string, replicaOf *uuid.UUID, gib int) testDatabase {
	f.t.Helper()
	rows := dbtest.NewDatabase(f.t, f.pool, dbtest.Database{
		Workspace: workspace, Name: name, ReplicaOf: replicaOf,
		Volume: &dbtest.BlockVolume{Region: "us-east-1", Zone: "us-east-1a", EC2VolumeID: "vol-" + name, SizeGiB: int32(gib)},
	})
	return testDatabase{name: name, id: rows.ID, workload: rows.Workload, release: rows.Release, volume: rows.Volume}
}

const owed = 2 * time.Hour

func (f *fixture) aged(d testDatabase) time.Time {
	f.t.Helper()
	created := time.Now().UTC().Truncate(MeteringPeriod).Add(-owed + 8*time.Minute + time.Second)
	dbtest.Exec(f.t, f.pool, "update block_volumes set created_at = $2 where id = $1", d.volume, created)
	return created
}

type billed struct {
	from, to   time.Time
	entries    int
	cost, want int64
}

func (f *fixture) billed(kind string, id uuid.UUID, bytes int64, rate func(RateCard) int64) billed {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(),
		"select started_at, ended_at, cost_nanos, stored_bytes from ledger_entries where source_kind = $1 and source_id = $2 order by started_at", kind, id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out billed
	for rows.Next() {
		var start, end time.Time
		var cost, stored int64
		if err := rows.Scan(&start, &end, &cost, &stored); err != nil {
			f.t.Fatal(err)
		}
		if out.entries == 0 {
			out.from = start
		} else if !start.Equal(out.to) {
			f.t.Fatalf("%s entries leave %s to %s unbilled", kind, out.to, start)
		}
		if stored != bytes {
			f.t.Fatalf("%s entry at %s holds %d bytes, want %d", kind, start, stored, bytes)
		}
		card, err := f.billing.rates.cardAt(start)
		if err != nil {
			f.t.Fatal(err)
		}
		out.to, out.entries, out.cost, out.want = end, out.entries+1, out.cost+cost, out.want+storageCost(rate(card), bytes, end.Sub(start))
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func attachedRate(c RateCard) int64 { return c.Disk.AttachedGiBMonth }

func volumeRate(c RateCard) int64 { return c.Platform.VolumeGiBMonth }

func TestADatabaseVolumeBillsItsProvisionedSizeWhileNoContainerHoldsIt(t *testing.T) {
	t.Parallel()
	const gib = 40
	for _, c := range []struct {
		name string
		end  string
	}{
		{name: "stopped"},
		{name: "deletion asked for", end: "update block_volumes set delete_requested_at = $2 where id = $1"},
		{name: "workspace deletion asked for", end: "update workspaces set state = 'deleting', deletion_requested_at = $2 where id = (select workspace_id from block_volumes where id = $1)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d := f.database(f.workspace(f.user()), gib)
			from := f.aged(d)
			end := from.Add(owed / 2)
			if c.end != "" {
				dbtest.Exec(t, f.pool, c.end, d.volume, end)
			}
			f.meter()
			got := f.billed(kindDatabaseVolume, d.volume, gib<<30, attachedRate)
			if !got.from.Equal(from) || got.want == 0 || got.cost != got.want {
				t.Fatalf("billed %d from %s, want its %d GiB's %d from %s", got.cost, got.from, gib, got.want, from)
			}
			if c.end != "" && !got.to.Equal(end) || c.end == "" && got.to.Sub(from) < owed-MeteringPeriod {
				t.Fatalf("billed through %s, from %s with an end at %s: %q", got.to, from, end, c.end)
			}
			f.meter()
			if again := f.billed(kindDatabaseVolume, d.volume, gib<<30, attachedRate); again != got {
				t.Fatalf("a repeated pass made %+v into %+v", got, again)
			}
		})
	}
}

func TestAGrownDatabaseVolumeBillsItsNewSizeFromWhenItGrew(t *testing.T) {
	t.Parallel()
	const was, grown = int64(10 << 30), int64(12 << 30)
	f := newFixture(t)
	d := f.database(f.workspace(f.user()), 10)
	created := f.aged(d)
	card, err := f.billing.rates.cardAt(created)
	if err != nil {
		t.Fatal(err)
	}
	f.meter()
	closed := f.cursor(kindDatabaseVolume, d.volume)
	dbtest.Exec(t, f.pool, "update block_volumes set size_gib = 12, target_gib = 12 where id = $1", d.volume)
	f.meter()
	if seen := f.cursor(kindDatabaseVolume, d.volume); !seen.After(closed) {
		t.Fatalf("the pass that saw the volume grow left its cursor at %s, want its old size billed up to that pass", seen)
	}
	created, at := created.Add(-time.Hour), f.elapse(kindDatabaseVolume, d.volume, time.Hour)
	f.meter()
	got := f.stretches(kindDatabaseVolume, d.volume, "stored_bytes", func(held int64, d time.Duration) int64 {
		return storageCost(card.Disk.AttachedGiBMonth, held, d)
	})
	if want := []stretch{{created, at, was}, {at, f.cursor(kindDatabaseVolume, d.volume), grown}}; !sameStretches(got, want) {
		t.Fatalf("billed %+v, want %+v", got, want)
	}
}

func TestADatabasesBackupsBillPastTheStorageItsDiskIncludes(t *testing.T) {
	t.Parallel()
	const gib = 40
	f := newFixture(t)
	ws := f.workspace(f.user())
	d := f.database(ws, gib)
	gone := f.database(ws, gib)
	dbtest.Exec(t, f.pool, "update databases set deleted_at = now() where id = $1", gone.id)
	taken := time.Now().UTC().Truncate(time.Microsecond).Add(-3 * time.Hour)
	const held = int64(gib << 30)
	type backup struct {
		name  string
		of    testDatabase
		state string
		bytes int64
		bills bool
		ends  time.Duration
	}
	var backups []backup
	for range databaseBackupDisksIncluded {
		backups = append(backups, backup{name: "one its disk's size includes", of: d, state: "ready", bills: true})
	}
	backups = append(backups,
		backup{name: "one past what its disk includes", of: d, state: "ready", bytes: held, bills: true},
		backup{name: "one of a deleted database, which has no disk", of: gone, state: "ready", bytes: held, bills: true},
		backup{name: "one that failed", of: d, state: "failed"},
		backup{name: "one deleted before a pass saw it", of: d, state: "deleting", bytes: held, bills: true, ends: 20 * time.Minute},
	)
	for n, c := range backups {
		at := taken.Add(time.Duration(n) * time.Minute)
		id := dbtest.One[uuid.UUID](t, f.pool, `
insert into block_volume_snapshots (workspace_id, region, block_volume_id, database_id, database_name, engine, major_version, kind, state, taken_at, bytes, expires_at)
values ($1, 'us-east-1', $2, $3, $4, 'postgres', 17, 'scheduled', $5, $6, case when $5 <> 'failed' then $7::bigint end,
        case when $8::float8 > 0 then $6::timestamptz + make_interval(secs => $8) end) returning id`,
			ws, c.of.volume, c.of.id, c.of.name, c.state, at, held, c.ends.Seconds())
		f.meter()
		f.meter()
		got := f.billed(kindDatabaseBackup, id, c.bytes, volumeRate)
		switch {
		case !c.bills && (got.entries != 0 || !f.closed(kindDatabaseBackup, id)):
			t.Fatalf("%s: billed %+v", c.name, got)
		case !c.bills:
		case !got.from.Equal(at) || got.cost != got.want || (c.bytes > 0) != (got.cost > 0):
			t.Fatalf("%s: billed %+v for %d bytes taken at %s", c.name, got, c.bytes, at)
		case c.ends == 0 && got.to.Sub(got.from) < owed, c.ends > 0 && (!got.to.Equal(at.Add(c.ends)) || !f.closed(kindDatabaseBackup, id)):
			t.Fatalf("%s: billed through %s from %s", c.name, got.to, at)
		}
	}
}

func TestAStandbyCostsHalfItsPrimary(t *testing.T) {
	t.Parallel()
	history := rateHistory()
	latest := history[len(history)-1].effectiveAt
	for _, owner := range billingOwners() {
		sizes, err := DatabaseSizePrices(latest, owner)
		if err != nil || len(sizes) == 0 {
			t.Fatalf("%s: %+v, %v", owner, sizes, err)
		}
		for _, s := range sizes {
			if standby := s.HighAvailabilityMonthlyNanos - s.MonthlyNanos; abs(2*standby-s.MonthlyNanos) > s.MonthlyNanos/100 {
				t.Fatalf("on %s a %s standby costs %d a month and its primary %d", owner, s.Name, standby, s.MonthlyNanos)
			}
		}
	}
}

func TestABackupBillsToItsEndWhatItHeldPastTheAllowance(t *testing.T) {
	t.Parallel()
	const gib = 10
	allowance := int64(gib<<30) * databaseBackupDisksIncluded
	for _, c := range []struct {
		name         string
		held         []int64
		dropDatabase bool
	}{
		{name: "deleted with the backups before it", held: []int64{allowance / 2, allowance / 2, allowance / 4}},
		{name: "inside the allowance when its database is deleted", held: []int64{allowance / 16}, dropDatabase: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ws := f.workspace(f.user())
			d := f.database(ws, gib)
			taken := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
			var ids []uuid.UUID
			var kept int64
			for n, held := range c.held {
				ids = append(ids, dbtest.One[uuid.UUID](t, f.pool, `
insert into block_volume_snapshots (workspace_id, region, block_volume_id, database_id, database_name, engine, major_version, kind, state, taken_at, bytes, data_bytes)
values ($1, 'us-east-1', $2, $3, $4, 'postgres', 17, 'scheduled', 'ready', $5, $6, $7) returning id`,
					ws, d.volume, d.id, d.name, taken.Add(time.Duration(n)*time.Second), int64(gib<<30), held))
				kept += held
			}
			f.meter()
			if c.dropDatabase {
				dbtest.Exec(t, f.pool, "update databases set deleted_at = now() where id = $1", d.id)
			}
			ended := dbtest.One[time.Time](t, f.pool, "update block_volume_snapshots set state = 'deleting', expires_at = now() where database_id = $1 returning expires_at", d.id)
			f.meter()
			last := c.held[len(c.held)-1]
			past := min(last, max(0, kept-allowance))
			got := f.billed(kindDatabaseBackup, ids[len(ids)-1], past, volumeRate)
			if !got.to.Equal(ended) || got.cost != got.want || (past > 0) != (got.cost > 0) {
				t.Fatalf("billed %+v through %s, want %d bytes to %s", got, got.to, past, ended)
			}
		})
	}
}

func TestABackupOfAReplicasVolumeIsBilledUnderItsDatabase(t *testing.T) {
	t.Parallel()
	const gib = 40
	f := newFixture(t)
	ws := f.workspace(f.user())
	d := f.database(ws, gib)
	replica := f.replica(ws, d, gib)
	backup := dbtest.One[uuid.UUID](t, f.pool, `
insert into block_volume_snapshots (workspace_id, region, block_volume_id, database_id, database_name, engine, major_version, kind, state, taken_at, bytes)
values ($1, 'us-east-1', $2, $3, $4, 'postgres', 17, 'scheduled', 'ready', now() - interval '3 hours', $5) returning id`,
		ws, replica.volume, d.id, d.name, int64(gib<<30))
	f.meter()
	under := dbtest.One[uuid.UUID](t, f.pool, "select distinct workload_id from ledger_entries where source_kind = $1 and source_id = $2",
		kindDatabaseBackup, backup)
	if under != d.workload {
		t.Fatalf("the backup is billed under workload %s, want the database's %s, not its replica's %s", under, d.workload, replica.workload)
	}
}

func TestDatabaseStorageIsFreeThroughAnUnfundedPeriod(t *testing.T) {
	t.Parallel()
	const gib = 40
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	d := f.database(ws, gib)
	f.account(owner)
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 0 where user_id = $1", owner)
	if _, err := f.billing.SweepRetention(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*)::int from unfunded_periods where user_id = $1", owner); n != 1 {
		t.Fatalf("%d retention periods for an unfunded account that holds a database volume", n)
	}
	dbtest.Exec(t, f.pool, "update unfunded_periods set started_at = $2 where user_id = $1", owner, f.aged(d))
	f.meter()
	if got := f.billed(kindDatabaseVolume, d.volume, gib<<30, attachedRate); got.entries == 0 || got.cost != 0 || got.want == 0 {
		t.Fatalf("through the period the volume billed %+v, want its bytes recorded at no charge", got)
	}
}

func TestAdmitDatabaseHoldsAWorkspaceToItsFundsAndDiskAllowance(t *testing.T) {
	t.Parallel()
	team, err := PlanFor(PlanTeam)
	if err != nil {
		t.Fatal(err)
	}
	allowed := int64(team.Entitlements.MaxWorkspaceDiskGiB)
	if allowed < 5 {
		t.Skipf("the Team plan allows %d GiB of disks; the rule needs five", allowed)
	}
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	f.setAccount(owner, "terms_version = $2", string(team.Terms))
	admit := func(req DatabaseRequest) error {
		req.Workspace = ws
		return pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return AdmitDatabase(t.Context(), tx, req) })
	}
	held := f.database(ws, 1)
	f.replica(ws, held, 1)
	dbtest.Exec(t, f.pool, "insert into disks (workspace_id, name, size_bytes, stored_bytes) values ($1, 'root', $2, 0)", ws, int64(1<<30))
	for _, c := range []struct {
		name     string
		req      DatabaseRequest
		refused  bool
		noCredit bool
	}{
		{name: "a new volume up to the allowance", req: DatabaseRequest{VolumeGiB: new(allowed - 3)}},
		{name: "a new volume past the allowance", req: DatabaseRequest{VolumeGiB: new(allowed - 2)}, refused: true},
		{name: "growing its nodes' volumes up to the allowance", req: DatabaseRequest{Database: &held.id, VolumeGiB: new(allowed - 1)}},
		{name: "growing its nodes' volumes past the allowance", req: DatabaseRequest{Database: &held.id, VolumeGiB: new(allowed)}, refused: true},
		{name: "starting with no credit", req: DatabaseRequest{Database: &held.id}, noCredit: true},
	} {
		if c.noCredit {
			dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 0 where user_id = $1", owner)
		}
		switch err := admit(c.req); {
		case c.noCredit && !paymentRequired(err), !c.noCredit && c.refused != limitReached(err), !c.noCredit && !c.refused && err != nil:
			t.Fatalf("%s: %v", c.name, err)
		}
	}
}

func TestAdmitDiskCountsDatabaseVolumes(t *testing.T) {
	t.Parallel()
	team, err := PlanFor(PlanTeam)
	if err != nil {
		t.Fatal(err)
	}
	allowed := team.Entitlements.MaxWorkspaceDiskGiB
	if allowed < 2 {
		t.Skipf("the Team plan allows %d GiB of disks; the rule needs two", allowed)
	}
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	f.setAccount(owner, "terms_version = $2", string(team.Terms))
	f.database(ws, allowed-1)
	admit := func(bytes int64) error {
		return pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return AdmitDisk(t.Context(), tx, ws, bytes) })
	}
	if err := admit(1 << 30); err != nil {
		t.Fatalf("a disk that fits beside the database's volume: %v", err)
	}
	if err := admit(2 << 30); !limitReached(err) {
		t.Fatalf("a disk that passes the allowance with the database's volume: %v", err)
	}
}

func TestADatabasesUsageIsOneRowThatSumsToItsCharges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	d := f.database(ws, 40)
	stopped := time.Now().UTC().Truncate(time.Microsecond)
	f.container(containerSpec{
		workspace: ws, host: f.host(time.Now()), release: &d.release, ready: stopped.Add(-10 * time.Minute), stopped: &stopped,
		cpuMillis: 1000, memoryBytes: 1 << 30,
	})
	standby := f.replica(ws, d, 40)
	f.container(containerSpec{
		workspace: ws, host: f.host(time.Now()), release: &standby.release, ready: stopped.Add(-10 * time.Minute), stopped: &stopped,
		cpuMillis: 1000, memoryBytes: 1 << 30,
	})
	dbtest.Exec(t, f.pool, `
insert into block_volume_snapshots (workspace_id, region, block_volume_id, database_id, database_name, engine, major_version, kind, state, taken_at, bytes)
values ($1, 'us-east-1', $2, $5, 'main', 'postgres', 17, 'manual', 'ready', $3, $4)`, ws, d.volume, stopped.Add(-3*time.Hour), int64(40<<30)*(databaseBackupDisksIncluded+1), d.id)
	f.aged(d)
	f.meter()

	charged := dbtest.One[int64](t, f.pool, "select coalesce(sum(cost_nanos), 0)::bigint from ledger_entries where user_id = $1", owner)
	kinds := dbtest.One[int](t, f.pool, "select count(distinct source_kind)::int from ledger_entries where user_id = $1 and cost_nanos > 0", owner)
	if kinds != 3 {
		t.Fatalf("charged %d over %d kinds of source, want the containers, the volumes and the backup", charged, kinds)
	}
	for _, group := range []apitypes.UsageCostGroup{apitypes.UsageCostGroupApp, apitypes.UsageCostGroupWorkload} {
		page, err := f.billing.Costs(t.Context(), owner, CostQuery{Start: stopped.Add(-6 * time.Hour), End: stopped.Add(time.Hour), GroupBy: group, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Rows) != 1 || page.CostNanos != charged {
			t.Fatalf("by %s: %d rows totalling %d, want one of %d: %+v", group, len(page.Rows), page.CostNanos, charged, page.Rows)
		}
		r := page.Rows[0]
		if r.Category == nil || *r.Category != apitypes.UsageCostCategoryDatabase || r.DatabaseId == nil || *r.DatabaseId != d.id ||
			r.DatabaseName == nil || r.DatabaseDeleted == nil || *r.DatabaseDeleted || r.AppId != nil || r.WorkloadId != nil {
			t.Fatalf("by %s: the row %+v, want the database's own, named and under no app", group, r)
		}
		var components int64
		for _, c := range r.Components {
			components += c.CostNanos
		}
		if r.CostNanos != charged || components != charged {
			t.Fatalf("by %s: the row costs %d in components of %d, want %d", group, r.CostNanos, components, charged)
		}
	}
}
