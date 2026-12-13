package billing

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// reloadingAccount is an account with automatic reload on, a card and a
// settled balance of balance.
func (f *fixture) reloadingAccount(balance int64) uuid.UUID {
	f.t.Helper()
	owner := f.user()
	f.setAccount(owner, "stripe_customer_id = $2, payment_method_attached_at = now(), reload_enabled = true, reload_threshold_cents = 1000, reload_amount_cents = 2000",
		"cus_"+owner.String())
	dbtest.Exec(f.t, f.pool, "update credit_lots set expires_at = effective_at + interval '1 second' where user_id = $1", owner)
	dbtest.Exec(f.t, f.pool, "update billing_balances set balance_nanos = $2, due = false where user_id = $1", owner, balance)
	return owner
}

func TestReloadDecidesFromASettledBalanceOnce(t *testing.T) {
	t.Parallel()
	f := newStripeFixture(t)
	owner := f.reloadingAccount(NanosPerUSD)
	// A reload that already succeeded granted its credit; the balance row
	// has not rolled it in yet.
	dbtest.Exec(t, f.pool, "insert into credit_purchases (user_id, kind, amount_nanos, status) values ($1, 'automatic', $2, 'succeeded')", owner, 20*NanosPerUSD)
	f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:done", amount: 20 * NanosPerUSD, effective: f.now()})
	if _, started, err := f.billing.startReload(t.Context(), owner); err != nil || started {
		t.Fatalf("reload with $21 settled: started %v, %v", started, err)
	}

	// Concurrent passes over a balance below the threshold start one.
	low := f.reloadingAccount(NanosPerUSD)
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for range 6 {
		wg.Go(func() {
			_, ok, err := f.billing.startReload(t.Context(), low)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				started++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if started != 1 {
		t.Fatalf("%d concurrent reloads started, want 1", started)
	}

	// A queued payment is cancelled, not charged, once reload is turned off.
	var queued uuid.UUID
	if err := f.pool.QueryRow(t.Context(), "select id from credit_purchases where user_id = $1 and kind = 'automatic'", low).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	f.setAccount(low, "reload_enabled = false")
	if err := f.billing.settlePurchase(t.Context(), queued); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := f.pool.QueryRow(t.Context(), "select status from credit_purchases where id = $1", queued).Scan(&status); err != nil || status != paymentCancelled {
		t.Fatalf("purchase after reload was turned off: %s %v", status, err)
	}
}

func TestMeteringMarksDueBehindAConcurrentRollup(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	rel := f.release(ws)
	f.account(owner)
	stopped := time.Now().UTC()
	c := f.container(containerSpec{workspace: ws, host: f.host(time.Now()), release: &rel.id, ready: stopped.Add(-time.Minute), stopped: &stopped, cpuMillis: 1000, memoryBytes: 1 << 30})

	// A rollup holds the balance, which is committed as due, and is about
	// to clear it.
	rollup, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rollup.Exec(t.Context(), "update billing_balances set due = false where user_id = $1", owner); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := f.billing.Meter(t.Context()); done <- err }()
	// Metering queues on the balance the rollup holds.
	dbtest.WaitForLockWaitsOr(t, f.pool, 1, func() bool { return len(done) > 0 })
	if err := rollup.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var cost int64
	for _, e := range f.ledger(c) {
		cost += e.cost
	}
	if b := f.balance(owner); cost == 0 || (!b.due && b.balance != TrialNanos-cost) {
		t.Fatalf("new cost %d written behind a rollup is neither due nor settled: %+v", cost, b)
	}
}

func TestConcurrentWorkspaceCreationsCountEachOther(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	free, err := PlanFor(PlanFree)
	if err != nil {
		t.Fatal(err)
	}
	limit := free.Entitlements.MaxWorkspaces.Max
	owner := f.user()
	var wg sync.WaitGroup
	for n := range limit + 3 {
		wg.Go(func() {
			_ = pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
				if err := AdmitWorkspace(t.Context(), tx, owner); err != nil {
					return err
				}
				_, err := tx.Exec(t.Context(), `
with ws as (insert into workspaces (name) values ('race' || $2::int) returning id)
insert into workspace_members (workspace_id, user_id, role) select id, $1, 'owner' from ws`, owner, n)
				return err
			})
		})
	}
	wg.Wait()
	var owned int
	if err := f.pool.QueryRow(t.Context(), "select count(*) from workspace_members where user_id = $1 and role = 'owner'", owner).Scan(&owned); err != nil {
		t.Fatal(err)
	}
	if owned != limit {
		t.Fatalf("Free account owns %d workspaces after concurrent creations, want its limit %d", owned, limit)
	}
}

// stubStripe stands in for Stripe's API where a test needs an object
// stripe-mock's fixtures cannot hold. Its answers are objects of the shapes
// Stripe's API reference documents, which stripe-mock's specification also
// holds.
func (f *fixture) stubStripe(answer func(request string) any) {
	f.t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		object := answer(r.Method + " " + r.URL.Path)
		if object == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(object)
	}))
	f.t.Cleanup(server.Close)
	f.billing = NewBilling(f.pool, Config{PublicURL: "https://lazycloud.test", SessionPool: f.pool,
		Stripe: StripeConfig{SecretKey: "sk_test_stub", WebhookSecret: "whsec_test", APIBase: server.URL}}, slog.New(slog.DiscardHandler))
}

func TestAPaidReloadWhoseResponseWasLostIsFoundByItsWebhook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.reloadingAccount(0)
	var id uuid.UUID
	if err := f.pool.QueryRow(t.Context(), "insert into credit_purchases (user_id, kind, amount_nanos) values ($1, 'automatic', $2) returning id",
		owner, 20*NanosPerUSD).Scan(&id); err != nil {
		t.Fatal(err)
	}
	f.stubStripe(func(request string) any {
		if request != "GET /v1/payment_intents/pi_lost" {
			return nil
		}
		return map[string]any{"id": "pi_lost", "object": "payment_intent", "status": "succeeded", "amount": 2000, "amount_received": 2000,
			"customer": "cus_" + owner.String(), "metadata": map[string]string{"credit_purchase_id": id.String()}}
	})
	if err := f.billing.processEvent(t.Context(), "payment_intent.succeeded", "pi_lost", "cus_"+owner.String()); err != nil {
		t.Fatal(err)
	}
	var status string
	var funded int64
	if err := f.pool.QueryRow(t.Context(), `select p.status, coalesce((select sum(l.amount_nanos) from credit_lots l where l.user_id = p.user_id and l.kind = 'purchased'), 0)::bigint
		from credit_purchases p where p.id = $1`, id).Scan(&status, &funded); err != nil {
		t.Fatal(err)
	}
	if status != paymentSucceeded || funded != 20*NanosPerUSD {
		t.Fatalf("purchase %s funded %d", status, funded)
	}
}
