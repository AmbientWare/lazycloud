package billing

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func (f *fixture) admit(req Request) (Grant, error) {
	f.t.Helper()
	var grant Grant
	err := pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error {
		var err error
		grant, err = Admit(f.t.Context(), tx, req)
		return err
	})
	return grant, err
}

// live inserts n live containers in workspace.
const insertPending = `insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, gpu_count)
	select $1, $2, (select workload_id from releases where id = $2), 'pending', 1, 1000, 1 << 30, $4 from generate_series(1, $3)`

func (f *fixture) live(workspace uuid.UUID, n, gpus int) {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, insertPending, workspace, f.release(workspace).id, n, gpus)
}

func (f *fixture) setAccount(user uuid.UUID, assignments string, args ...any) {
	f.t.Helper()
	f.account(user)
	dbtest.Exec(f.t, f.pool, "update billing_accounts set "+assignments+" where user_id = $1", append([]any{user}, args...)...)
}

func paymentRequired(err error) bool {
	return apitypes.CodeOf(err) == apitypes.PaymentRequired
}

func limitReached(err error) bool {
	return apitypes.CodeOf(err) == apitypes.LimitReached
}

func TestAdmitRefusesWorkTheAccountCannotPayFor(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)

	if _, err := f.admit(Request{Workspace: ws, Cold: true}); err != nil {
		t.Fatalf("a new account's trial credit admits work: %v", err)
	}
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 0 where user_id = $1", owner)
	if _, err := f.admit(Request{Workspace: ws}); !paymentRequired(err) {
		t.Fatalf("no credit: %v", err)
	}
	// Accrued cost of live containers counts against the balance.
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 100, accrued_nanos = 100 where user_id = $1", owner)
	if _, err := f.admit(Request{Workspace: ws}); !paymentRequired(err) {
		t.Fatalf("credit spent by running containers: %v", err)
	}
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = $2, accrued_nanos = 0, month_spent_nanos = $2 where user_id = $1", owner, 5*NanosPerUSD)
	f.setAccount(owner, "monthly_usage_limit_nanos = $2", 5*NanosPerUSD)
	if _, err := f.admit(Request{Workspace: ws}); !paymentRequired(err) {
		t.Fatalf("monthly limit reached: %v", err)
	}
	// A limit of zero blocks new work.
	dbtest.Exec(t, f.pool, "update billing_balances set month_spent_nanos = 0 where user_id = $1", owner)
	f.setAccount(owner, "monthly_usage_limit_nanos = 0")
	if _, err := f.admit(Request{Workspace: ws}); !paymentRequired(err) {
		t.Fatalf("zero limit: %v", err)
	}
	f.setAccount(owner, "monthly_usage_limit_nanos = null, status = 'past_due'")
	if _, err := f.admit(Request{Workspace: ws}); !paymentRequired(err) {
		t.Fatalf("past due: %v", err)
	}
	// A waived account needs no credit and is never past due.
	f.setAccount(owner, "complimentary_since = now()")
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = -1 where user_id = $1", owner)
	if _, err := f.admit(Request{Workspace: ws, Start: 1}); err != nil {
		t.Fatalf("complimentary: %v", err)
	}
}

func TestAdmitCapsContainersAtTheAccountsConcurrency(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	other := f.workspace(owner)
	free, err := PlanFor(PlanFree)
	if err != nil {
		t.Fatal(err)
	}
	limits := free.Entitlements
	f.live(ws, noCardMaxCPUContainers-4, 0)
	f.live(other, 3, 0)

	// Without a saved card the account runs at the no-card limit, counted
	// across its workspaces.
	grant, err := f.admit(Request{Workspace: ws, Start: 5})
	if err != nil || grant.Start != 1 {
		t.Fatalf("grant %+v, %v; want 1 of 5 under the no-card limit", grant, err)
	}
	f.live(ws, 1, 0)
	if _, err := f.admit(Request{Workspace: other, Cold: true}); !limitReached(err) {
		t.Fatalf("cold work at the limit: %v", err)
	}
	if grant, err := f.admit(Request{Workspace: ws, Start: 2}); err != nil || grant.Start != 0 {
		t.Fatalf("grant at the limit %+v, %v", grant, err)
	}

	// A saved card unlocks the plan's limits. GPUs are their own pool,
	// counted by card: all but one are held, so a two-card container would
	// pass the limit and one one-card container fits.
	f.setAccount(owner, "payment_method_attached_at = now()")
	f.live(other, 1, limits.MaxGPUs-1)
	if _, err := f.admit(Request{Workspace: ws, Cold: true, GPUs: 2}); !limitReached(err) {
		t.Fatalf("GPUs past the limit: %v", err)
	}
	if grant, err := f.admit(Request{Workspace: ws, Start: 3, GPUs: 1}); err != nil || grant.Start != 1 {
		t.Fatalf("GPU grant %+v, %v; want 1", grant, err)
	}
	// Neither pool counts the other's containers.
	want := limits.MaxCPUContainers - noCardMaxCPUContainers
	if grant, err := f.admit(Request{Workspace: ws, Start: limits.MaxCPUContainers}); err != nil || grant.Start != want {
		t.Fatalf("grant with a card %+v, %v; want %d", grant, err, want)
	}
}

func TestConcurrentStartsCountEachOther(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	var wg sync.WaitGroup
	for range noCardMaxCPUContainers/3 + 2 {
		wg.Go(func() {
			err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
				grant, err := Admit(t.Context(), tx, Request{Workspace: ws, Start: 3})
				if err != nil {
					return err
				}
				_, err = tx.Exec(t.Context(), insertPending, ws, rel.id, grant.Start, 0)
				return err
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var n int
	if err := f.pool.QueryRow(t.Context(), "select count(*) from containers where workspace_id = $1", ws).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != noCardMaxCPUContainers {
		t.Fatalf("%d containers started, want the limit %d", n, noCardMaxCPUContainers)
	}
}

func (f *fixture) admitWorkspace(owner uuid.UUID) error {
	f.t.Helper()
	return pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error { return AdmitWorkspace(f.t.Context(), tx, owner) })
}

func (f *fixture) admitMember(ws uuid.UUID, who Candidate) error {
	f.t.Helper()
	return pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error { return AdmitMember(f.t.Context(), tx, ws, who) })
}

func (f *fixture) member(ws, user uuid.UUID) {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, "insert into workspace_members (workspace_id, user_id, role) values ($1, $2, 'member')", ws, user)
}

func (f *fixture) email(user uuid.UUID) string {
	f.t.Helper()
	var email string
	if err := f.pool.QueryRow(f.t.Context(), "select email from users where id = $1", user).Scan(&email); err != nil {
		f.t.Fatal(err)
	}
	return email
}

func TestWorkspaceAndMemberLimitsFollowThePlan(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	plan := func(id PlanID) Plan {
		t.Helper()
		p, err := PlanFor(id)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	free, team, business := plan(PlanFree), plan(PlanTeam), plan(PlanBusiness)
	owner := f.user()
	var ws uuid.UUID
	for n := range free.Entitlements.MaxWorkspaces.Max {
		if err := f.admitWorkspace(owner); err != nil {
			t.Fatalf("Free's workspace %d: %v", n+1, err)
		}
		if w := f.workspace(owner); n == 0 {
			ws = w
		}
	}
	if err := f.admitWorkspace(owner); !limitReached(err) {
		t.Fatalf("a workspace past Free's limit: %v", err)
	}
	for range free.Entitlements.MaxMembers - 1 {
		f.member(ws, f.user())
	}
	if err := f.admitMember(ws, Candidate{Email: "guest@example.test"}); !limitReached(err) {
		t.Fatalf("a member past Free's limit: %v", err)
	}

	// A scheduled downgrade holds additions to the plan it moves to.
	f.setAccount(owner, "terms_version = $2, payment_method_attached_at = now(), scheduled_terms_version = $3, scheduled_change_at = now() + interval '10 days'",
		string(TermsTeam), string(TermsFree))
	if err := f.admitWorkspace(owner); !limitReached(err) {
		t.Fatalf("a second workspace while Free is scheduled: %v", err)
	}
	if err := f.admitMember(ws, Candidate{Email: "guest@example.test"}); !limitReached(err) {
		t.Fatalf("a member while Free is scheduled: %v", err)
	}

	f.setAccount(owner, "scheduled_terms_version = null, scheduled_change_at = null")
	if err := f.admitWorkspace(owner); err != nil {
		t.Fatalf("Team's second workspace: %v", err)
	}
	second := f.workspace(owner)
	for range team.Entitlements.MaxMembers - 1 - free.Entitlements.MaxMembers {
		f.member(ws, f.user())
	}
	bob, carol := f.user(), f.user()
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 0 where user_id = $1", owner)
	if err := f.admitMember(ws, Candidate{Email: f.email(bob)}); err != nil {
		t.Fatalf("Team's last included seat: %v", err)
	}
	dbtest.Exec(t, f.pool, "insert into invitations (workspace_id, email, role, token_hash, expires_at) values ($1, $2, 'member', sha256('i'), now() + interval '1 day')", second, f.email(bob))
	if err := f.admitMember(ws, Candidate{Email: f.email(carol)}); !limitReached(err) {
		t.Fatalf("invitation past the included seats: %v", err)
	}
	// Accepting counts members only, and someone already in another of the
	// owner's workspaces takes no seat.
	if err := f.admitMember(second, Candidate{User: &bob}); err != nil {
		t.Fatalf("accepting the held seat: %v", err)
	}
	f.member(second, bob)
	if err := f.admitMember(ws, Candidate{User: &bob}); err != nil {
		t.Fatalf("a member of another workspace: %v", err)
	}
	if err := f.admitMember(ws, Candidate{User: &carol}); !limitReached(err) {
		t.Fatalf("a person past the included seats: %v", err)
	}
	f.setAccount(owner, "terms_version = $2", string(business.Terms))
	for range business.Entitlements.MaxMembers - team.Entitlements.MaxMembers {
		f.member(ws, f.user())
	}
	if err := f.admitMember(ws, Candidate{User: &carol}); !paymentRequired(err) {
		t.Fatalf("a seat without credit: %v", err)
	}
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = $2 where user_id = $1", owner, NanosPerUSD)
	if err := f.admitMember(ws, Candidate{User: &carol}); err != nil {
		t.Fatalf("a paid seat: %v", err)
	}
	f.setAccount(owner, "terms_version = $2", string(team.Terms))

	// A pending plan change holds every plan-limited addition.
	dbtest.Exec(t, f.pool, "insert into plan_changes (user_id, from_terms, to_terms) values ($1, $2, $3)", owner, string(TermsTeam), string(TermsBusiness))
	if err := f.admitWorkspace(owner); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("workspace during a plan change: %v", err)
	}
	if err := f.admitMember(ws, Candidate{Email: "x@example.test"}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("member during a plan change: %v", err)
	}
}

func TestCapabilitiesFollowThePlan(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	plan := func(id PlanID) Entitlements {
		t.Helper()
		p, err := PlanFor(id)
		if err != nil {
			t.Fatal(err)
		}
		return p.Entitlements
	}
	free, team, business := plan(PlanFree), plan(PlanTeam), plan(PlanBusiness)
	gate := func(fn func(pgx.Tx) error) error {
		t.Helper()
		return pgx.BeginFunc(t.Context(), f.pool, fn)
	}
	domain := func(tx pgx.Tx) error { return AdmitCustomDomain(t.Context(), tx, ws) }
	cloud := func(tx pgx.Tx) error { return AdmitConnectedCloud(t.Context(), tx, owner) }
	disk := func(gib int) func(pgx.Tx) error {
		return func(tx pgx.Tx) error { return AdmitDisk(t.Context(), tx, ws, int64(gib)*bytesPerGiB) }
	}
	retention := func(workspace uuid.UUID) int {
		t.Helper()
		got, err := Retention(t.Context(), f.pool, workspace)
		if err != nil {
			t.Fatal(err)
		}
		return int(got / (24 * time.Hour))
	}
	// A workspace whose owner billing has not seen is on Free.
	if got := retention(ws); got != free.RetentionDays {
		t.Fatalf("retention with no account: %d days, want Free's %d", got, free.RetentionDays)
	}
	if err := gate(domain); !paymentRequired(err) {
		t.Fatalf("domain on Free: %v", err)
	}
	if err := gate(disk(free.MaxWorkspaceDiskGiB + 1)); !limitReached(err) {
		t.Fatalf("past Free's disks: %v", err)
	}
	if _, err := f.admit(Request{Workspace: ws, Pinned: true}); !paymentRequired(err) {
		t.Fatalf("pinned region on Free: %v", err)
	}
	// Without a card only the trial GPU models.
	for _, model := range enabledGPUs() {
		trial := slices.Contains(noCardGPUs(), model)
		if _, err := f.admit(Request{Workspace: ws, GPUs: 1, GPUModels: []GPUType{model}}); paymentRequired(err) == trial || trial && err != nil {
			t.Fatalf("%s without a card: %v, want it admitted: %t", model, err, trial)
		}
	}
	grant, err := f.admit(Request{Workspace: ws, GPUs: 1, GPUModels: []GPUType{GPUAny}})
	if err != nil || len(grant.GPUModels) == 0 || slices.ContainsFunc(grant.GPUModels, func(m GPUType) bool { return !slices.Contains(noCardGPUs(), m) }) {
		t.Fatalf("any model without a card: %+v %v, want only trial models", grant, err)
	}

	f.setAccount(owner, "terms_version = $2", string(TermsTeam))
	if err := gate(domain); err != nil {
		t.Fatalf("domain on Team: %v", err)
	}
	if err := gate(disk(team.MaxWorkspaceDiskGiB)); err != nil {
		t.Fatalf("Team's disks: %v", err)
	}
	if err := gate(disk(team.MaxWorkspaceDiskGiB + 1)); !limitReached(err) {
		t.Fatalf("past Team's disks: %v", err)
	}
	if _, err := f.admit(Request{Workspace: ws, Pinned: true}); err != nil {
		t.Fatalf("pinned region on Team: %v", err)
	}
	if err := gate(cloud); !paymentRequired(err) {
		t.Fatalf("connected cloud on Team: %v", err)
	}
	f.setAccount(owner, "terms_version = $2", string(TermsBusiness))
	if err := gate(cloud); err != nil {
		t.Fatalf("connected cloud on Business: %v", err)
	}
	// A waived account gets the top plan's whatever terms it holds.
	f.setAccount(owner, "terms_version = $2, complimentary_since = now()", string(TermsFree))
	if got := retention(ws); got != business.RetentionDays {
		t.Fatalf("retention of a waived account: %d days, want Business's %d", got, business.RetentionDays)
	}
}

func TestPlanChangesCannotGoBelowHeldLimits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	plan := func(id PlanID) Plan {
		t.Helper()
		p, err := PlanFor(id)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	free := plan(PlanFree).Entitlements
	owner := f.user()
	f.setAccount(owner, "terms_version = $2, payment_method_attached_at = now()", string(TermsTeam))
	for range free.MaxWorkspaces.Max + 1 {
		f.workspace(owner)
	}
	if err := planFits(t.Context(), f.billing.queries, owner, plan(PlanFree), true); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("moving to Free with more workspaces than it allows: %v", err)
	}
	crowded := f.user()
	f.setAccount(crowded, "terms_version = $2, payment_method_attached_at = now()", string(TermsTeam))
	crowdedWS := f.workspace(crowded)
	for range free.MaxMembers {
		f.member(crowdedWS, f.user())
	}
	if err := planFits(t.Context(), f.billing.queries, crowded, plan(PlanFree), true); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("moving to Free with more members than it allows: %v", err)
	}
	for range plan(PlanBusiness).Entitlements.MaxMembers {
		f.member(f.workspace(crowded), f.user())
	}
	if err := planFits(t.Context(), f.billing.queries, crowded, plan(PlanBusiness), true); err != nil {
		t.Fatalf("moving to Business with more members than it includes: %v", err)
	}
	if err := planFits(t.Context(), f.billing.queries, owner, plan(PlanBusiness), true); err != nil {
		t.Fatalf("moving up: %v", err)
	}

	// A connected AWS account holds the account to the plan that includes it.
	dbtest.Exec(t, f.pool, "insert into cloud_connections (account_id, aws_account_id, phase) values ($1, '111111111111', 'ready')", owner)
	if err := planFits(t.Context(), f.billing.queries, owner, plan(PlanTeam), true); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("moving off Business with a connected AWS account: %v", err)
	}
	if account, err := f.billing.Account(t.Context(), owner); err != nil || account.Usage.ConnectedClouds != 1 {
		t.Fatalf("usage %+v: %v", account.Usage, err)
	}

	activeRelease := func(ws uuid.UUID, spec string) {
		r := f.release(ws)
		dbtest.Exec(t, f.pool, "update releases set spec = $2::jsonb where id = $1", r.id, spec)
		dbtest.Exec(t, f.pool, "update workloads set active_release_id = $2 where id = $1", r.workload, r.id)
	}
	for _, held := range []struct {
		name string
		hold func(owner, ws uuid.UUID)
	}{
		{"a disk", func(_, ws uuid.UUID) {
			dbtest.Exec(t, f.pool, "insert into disks (workspace_id, name, size_bytes) values ($1, 'd', $2)", ws, bytesPerGiB)
		}},
		{"a custom domain", func(owner, _ uuid.UUID) {
			dbtest.Exec(t, f.pool, "insert into custom_domains (user_id, hostname, phase) values ($1, $2, 'ready')", owner, owner.String()+".example.com")
		}},
		{"a workload in a chosen region", func(_, ws uuid.UUID) {
			activeRelease(ws, `{"placement": {"region": "us-east"}}`)
		}},
		{"warm minimums past Free's concurrency", func(_, ws uuid.UUID) {
			activeRelease(ws, fmt.Sprintf(`{"autoscaler": {"min_containers": %d}}`, free.MaxCPUContainers+1))
		}},
	} {
		owner := f.user()
		f.setAccount(owner, "terms_version = $2, payment_method_attached_at = now()", string(TermsTeam))
		ws := f.workspace(owner)
		if err := planFits(t.Context(), f.billing.queries, owner, plan(PlanFree), true); err != nil {
			t.Fatalf("%s: moving to Free before holding it: %v", held.name, err)
		}
		held.hold(owner, ws)
		if err := planFits(t.Context(), f.billing.queries, owner, plan(PlanFree), true); apitypes.CodeOf(err) != apitypes.Conflict {
			t.Fatalf("moving to Free with %s: %v", held.name, err)
		}
	}
}
