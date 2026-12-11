package billing

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

type fixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	billing *Billing
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := dbtest.New(t)
	f := &fixture{t: t, pool: pool, billing: NewBilling(pool, Config{PublicURL: "https://lazycloud.test", SessionPool: pool}, slog.New(slog.NewTextHandler(io.Discard, nil)))}
	// Containers' measured use is complete through tomorrow unless a test
	// holds the rollup watermark back.
	dbtest.Exec(t, f.pool, "update container_metric_rollup set rolled_through = now() + interval '1 day'")
	return f
}

var names atomic.Int64

func (f *fixture) user() uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	email := fmt.Sprintf("u%d@example.test", names.Add(1))
	if err := f.pool.QueryRow(f.t.Context(), "insert into users (email) values ($1) returning id", email).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// workspace inserts a workspace owned by owner.
func (f *fixture) workspace(owner uuid.UUID) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	name := fmt.Sprintf("ws%d", names.Add(1))
	err := f.pool.QueryRow(f.t.Context(), `
with ws as (insert into workspaces (name) values ($1) returning id),
     m as (insert into workspace_members (workspace_id, user_id, role) select id, $2, 'owner' from ws)
select id from ws`, name, owner).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

type release struct{ app, workload, id uuid.UUID }

// release inserts an app, a function and its release in workspace.
func (f *fixture) release(workspace uuid.UUID) release {
	f.t.Helper()
	var r release
	err := f.pool.QueryRow(f.t.Context(), `
with app as (insert into apps (workspace_id, name, state) values ($1, 'a' || $2::bigint, 'active') returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id, app_id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{}'::jsonb, sha256('spec'), sha256('src') from wl returning id, workload_id)
select wl.app_id, wl.id, rel.id from wl, rel`, workspace, names.Add(1)).Scan(&r.app, &r.workload, &r.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// host inserts an online host last seen at lastSeen.
func (f *fixture) host(lastSeen time.Time) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	err := f.pool.QueryRow(f.t.Context(), `
insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, last_seen_at)
values ('h', sha256(gen_random_uuid()::text::bytea), 'online', 64000, 1 << 40, $1) returning id`, lastSeen).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

type containerSpec struct {
	workspace, host uuid.UUID
	release         *uuid.UUID
	build           *uuid.UUID
	ready           time.Time
	stopped         *time.Time
	reason          string
	cpuMillis       int64
	memoryBytes     int64
}

// container inserts a container that became ready at spec.ready and is
// draining, or stopped when spec.stopped is set.
func (f *fixture) container(spec containerSpec) uuid.UUID {
	f.t.Helper()
	state := "ready"
	var reason *string
	if spec.stopped != nil {
		state = "stopped"
		r := spec.reason
		if r == "" {
			r = "stopped"
		}
		reason = &r
	}
	var id uuid.UUID
	err := f.pool.QueryRow(f.t.Context(), `
insert into containers (workspace_id, release_id, workload_id, image_build_id, state, host_id, slots, cpu_millis, memory_bytes,
                        assigned_at, ready_at, stopped_at, stop_reason)
values ($1, $2, (select workload_id from releases where id = $2), $10, $3, $4, 1, $5, $6, $7, $7, $8, $9) returning id`,
		spec.workspace, spec.release, state, spec.host, spec.cpuMillis, spec.memoryBytes, spec.ready, spec.stopped, reason, spec.build).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// imageBuild inserts a finished build of a new image in workspace.
func (f *fixture) imageBuild(workspace uuid.UUID) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	err := f.pool.QueryRow(f.t.Context(), `
with image as (
    insert into images (digest, id, dockerfile, python_version, architecture)
    values (sha256($1::bytea), 'img_' || left(encode(sha256($1::bytea), 'hex'), 24), 'FROM x', '3.12', 'amd64') returning digest
)
insert into image_builds (image_digest, state, workspace_id, deadline_at, finished_at)
select digest, 'succeeded', $2, now() + interval '1 hour', now() from image returning id`, []byte(uuid.NewString()), workspace).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) meter() MeterResult {
	f.t.Helper()
	result, err := f.billing.Meter(f.t.Context())
	if err != nil {
		f.t.Fatalf("meter: %v", err)
	}
	return result
}

func (f *fixture) rollup() {
	f.t.Helper()
	if _, err := f.billing.Rollup(f.t.Context()); err != nil {
		f.t.Fatalf("rollup: %v", err)
	}
}

func (f *fixture) seatRate(at time.Time) int64 {
	f.t.Helper()
	history := rateHistory()
	latest, err := rates{history: history}.cardAt(history[len(history)-1].effectiveAt)
	if err != nil {
		f.t.Fatal(err)
	}
	if latest.Platform.SeatMonth == 0 {
		f.t.Fatal("the rate card publishes no seat rate")
	}
	earlier := slices.DeleteFunc(history, func(c rateChange) bool { return !c.effectiveAt.Before(at) })
	f.billing.rates = rates{history: append(earlier, rateChange{version: latest.Version, effectiveAt: at, platform: &latest.Platform})}
	return latest.Platform.SeatMonth
}

func (f *fixture) seatAccount(extra int) (owner, workspace uuid.UUID, members []uuid.UUID) {
	f.t.Helper()
	plan, err := PlanFor(PlanBusiness)
	if err != nil {
		f.t.Fatal(err)
	}
	owner = f.user()
	workspace = f.workspace(owner)
	f.setAccount(owner, "terms_version = $2, payment_method_attached_at = now()", string(plan.Terms))
	for range plan.Entitlements.MaxMembers - 1 + extra {
		member := f.user()
		f.member(workspace, member)
		members = append(members, member)
	}
	return owner, workspace, members
}

// elapse moves what a source has billed, its cursor and its entries, back by
// d, as if d had passed since, and returns where its cursor then stands.
func (f *fixture) elapse(kind string, id uuid.UUID, d time.Duration) time.Time {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, "update ledger_entries set started_at = started_at - make_interval(secs => $3), ended_at = ended_at - make_interval(secs => $3) where source_kind = $1 and source_id = $2",
		kind, id, d.Seconds())
	return dbtest.One[time.Time](f.t, f.pool, "update usage_cursors set billed_through = billed_through - make_interval(secs => $3) where source_kind = $1 and source_id = $2 returning billed_through",
		kind, id, d.Seconds())
}

func (f *fixture) cursor(kind string, id uuid.UUID) time.Time {
	f.t.Helper()
	return dbtest.One[time.Time](f.t, f.pool, "select billed_through from usage_cursors where source_kind = $1 and source_id = $2", kind, id)
}

func (f *fixture) closed(kind string, id uuid.UUID) bool {
	f.t.Helper()
	billed, err := Billed(f.t.Context(), f.pool, StoredSource(kind), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return billed
}

// stretch is a run of a source's entries, end to start, that hold one
// amount.
type stretch struct {
	from, to time.Time
	held     int64
}

// stretches reads a source's entries as stretches of the amount in column,
// checking each entry costs what cost says of its amount and time.
func (f *fixture) stretches(kind string, id uuid.UUID, column string, cost func(held int64, d time.Duration) int64) []stretch {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(),
		"select started_at, ended_at, "+column+"::bigint, cost_nanos from ledger_entries where source_kind = $1 and source_id = $2 order by started_at", kind, id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []stretch
	for rows.Next() {
		var e stretch
		var got int64
		if err := rows.Scan(&e.from, &e.to, &e.held, &got); err != nil {
			f.t.Fatal(err)
		}
		if want := cost(e.held, e.to.Sub(e.from)); got != want {
			f.t.Fatalf("the %s entry at %s holding %d costs %d, want %d", kind, e.from, e.held, got, want)
		}
		if n := len(out) - 1; n >= 0 && out[n].held == e.held && out[n].to.Equal(e.from) {
			out[n].to = e.to
			continue
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func sameStretches(got, want []stretch) bool {
	return slices.EqualFunc(got, want, func(a, b stretch) bool { return a.from.Equal(b.from) && a.to.Equal(b.to) && a.held == b.held })
}

type ledgerRow struct {
	start, end time.Time
	version    string
	cost       int64
}

func (f *fixture) ledger(container uuid.UUID) []ledgerRow {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(),
		"select started_at, ended_at, pricing_version, cost_nanos from ledger_entries where source_id = $1 order by started_at", container)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []ledgerRow
	for rows.Next() {
		var r ledgerRow
		if err := rows.Scan(&r.start, &r.end, &r.version, &r.cost); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

type balanceRow struct {
	balance, accrued, monthSpent int64
	live                         int
	due                          bool
}

func (f *fixture) balance(user uuid.UUID) balanceRow {
	f.t.Helper()
	var b balanceRow
	err := f.pool.QueryRow(f.t.Context(),
		"select balance_nanos, accrued_nanos, month_spent_nanos, live_containers, due from billing_balances where user_id = $1", user).
		Scan(&b.balance, &b.accrued, &b.monthSpent, &b.live, &b.due)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// expected is what shape costs for d under the card in force at at.
func (f *fixture) expected(at time.Time, shape Shape, d time.Duration) int64 {
	f.t.Helper()
	card, err := f.billing.rates.cardAt(at)
	if err != nil {
		f.t.Fatal(err)
	}
	charge, err := card.price(shape, d)
	if err != nil {
		f.t.Fatal(err)
	}
	return charge.Total()
}
