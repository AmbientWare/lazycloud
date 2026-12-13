//go:build cloudaccount

package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// testModeWebhookSecret signs the deliveries this test hands to
// ReceiveWebhook; Stripe never sends to it.
const testModeWebhookSecret = "whsec_lazycloud_test_mode"

// TestStripeTestMode runs billing's payment flows against real Stripe test
// mode: the card, credit purchase, reload, plan change and portal calls,
// and deliveries of the events Stripe recorded for them. It builds only
// under the cloudaccount tag (go test -tags cloudaccount), needs a test-mode
// secret key in LAZYCLOUD_TEST_STRIPE_API_KEY and refuses any other key. It
// deletes the customer it creates; the plan prices and the
// portal configuration stay, as the platform reuses them.
func TestStripeTestMode(t *testing.T) {
	t.Parallel()
	key := os.Getenv("LAZYCLOUD_TEST_STRIPE_API_KEY")
	if key == "" {
		t.Fatal("real Stripe test mode: set LAZYCLOUD_TEST_STRIPE_API_KEY to a test-mode secret key")
	}
	if !strings.HasPrefix(key, "sk_test_") && !strings.HasPrefix(key, "rk_test_") {
		t.Fatal("LAZYCLOUD_TEST_STRIPE_API_KEY is not a test-mode key")
	}
	f := newFixture(t)
	f.billing = NewBilling(f.pool, Config{PublicURL: "https://lazycloud.test", SessionPool: f.pool,
		Stripe: StripeConfig{SecretKey: key, WebhookSecret: testModeWebhookSecret}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := t.Context()
	client := f.billing.stripe.client
	started := time.Now().Add(-time.Minute)
	owner := f.user()
	f.account(owner)

	var customer string
	t.Cleanup(func() {
		if customer == "" {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := client.V1Customers.Delete(cleanup, customer, nil); err != nil {
			t.Errorf("delete test customer %s: %v", customer, err)
		}
	})
	stripeIDs := func() (customer, subscription *string) {
		t.Helper()
		ids, err := f.billing.queries.StripeIdentity(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		return ids.StripeCustomerID, ids.StripeSubscriptionID
	}

	// deliver signs the event Stripe recorded about object, of kind, and
	// hands it to the webhook endpoint and processing.
	deliver := func(kind stripe.EventType, object string) {
		t.Helper()
		event := testkit.Await(t, fmt.Sprintf("stripe records a %s event about %s", kind, object), func() (*stripe.Event, bool) {
			params := &stripe.EventListParams{Type: stripe.String(string(kind)), CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: started.Unix()}}
			for e, err := range client.V1Events.List(ctx, params).All(ctx) {
				if err != nil {
					t.Fatalf("list %s events: %v", kind, err)
				}
				if e.GetObjectValue("id") == object {
					return e, true
				}
			}
			return nil, false
		})
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: payload, Secret: testModeWebhookSecret})
		if err := f.billing.ReceiveWebhook(ctx, signed.Payload, signed.Header); err != nil {
			t.Fatalf("receive %s: %v", kind, err)
		}
		if _, err := f.billing.ProcessEvents(ctx); err != nil {
			t.Fatalf("process %s: %v", kind, err)
		}
		var processed bool
		var lastError string
		if err := f.pool.QueryRow(ctx, "select processed_at is not null, last_error from stripe_events where id = $1", event.ID).Scan(&processed, &lastError); err != nil {
			t.Fatal(err)
		}
		if !processed || lastError != "" {
			t.Fatalf("%s %s: processed %v, error %q", kind, event.ID, processed, lastError)
		}
	}
	hosted := apitypes.HostedSessionRequest{ReturnUrl: "https://lazycloud.test/billing"}

	// The customer is created on first need, by the card setup page.
	if c, _ := stripeIDs(); c != nil {
		t.Fatal("a new account already has a Stripe customer")
	}
	setup, err := f.billing.PaymentMethodSession(ctx, owner, hosted)
	if err != nil || !strings.HasPrefix(setup, "https://checkout.stripe.com/") {
		t.Fatalf("card setup page %q: %v", setup, err)
	}
	c, _ := stripeIDs()
	if c == nil {
		t.Fatal("card setup recorded no customer")
	}
	customer = *c
	if again, err := f.billing.customerFor(ctx, owner); err != nil || again != customer {
		t.Fatalf("second customer %q: %v", again, err)
	}
	created, err := client.V1Customers.Retrieve(ctx, customer, nil)
	if err != nil || created.Metadata["lazycloud_user"] != owner.String() || created.Email != f.email(owner) {
		t.Fatalf("customer %+v: %v", created, err)
	}

	// Stripe's hosted page cannot be completed through the API; a test card
	// attached to the customer raises the same payment_method.attached.
	method, err := client.V1PaymentMethods.Attach(ctx, "pm_card_visa", &stripe.PaymentMethodAttachParams{Customer: stripe.String(customer)})
	if err != nil {
		t.Fatalf("attach test card: %v", err)
	}
	deliver(stripe.EventTypePaymentMethodAttached, method.ID)
	var hasCard bool
	if err := f.pool.QueryRow(ctx, "select payment_method_attached_at is not null from billing_accounts where user_id = $1", owner).Scan(&hasCard); err != nil || !hasCard {
		t.Fatalf("card after delivery: %v %v", hasCard, err)
	}
	if cust, err := client.V1Customers.Retrieve(ctx, customer, nil); err != nil || cust.InvoiceSettings.DefaultPaymentMethod == nil || cust.InvoiceSettings.DefaultPaymentMethod.ID != method.ID {
		t.Fatalf("default card: %v", err)
	}

	// A credit purchase opens Checkout; an abandoned one is cancelled by
	// Stripe's delivery of its expiry.
	purchase, err := f.billing.BuyCredit(ctx, owner, apitypes.CreditPurchaseRequest{AmountCents: 1000, RequestKey: uuid.New(), ReturnUrl: hosted.ReturnUrl})
	if err != nil || purchase.CheckoutUrl == nil || !strings.HasPrefix(*purchase.CheckoutUrl, "https://checkout.stripe.com/") {
		t.Fatalf("credit purchase %+v: %v", purchase, err)
	}
	var session string
	if err := f.pool.QueryRow(ctx, "select checkout_session_id from credit_purchases where id = $1", purchase.Id).Scan(&session); err != nil {
		t.Fatal(err)
	}
	if _, err := client.V1CheckoutSessions.Expire(ctx, session, nil); err != nil {
		t.Fatalf("expire checkout: %v", err)
	}
	deliver(stripe.EventTypeCheckoutSessionExpired, session)
	if p, err := f.billing.creditPurchase(ctx, owner, purchase.Id); err != nil || p.Status != apitypes.CreditPaymentStatus(paymentCancelled) {
		t.Fatalf("abandoned purchase %+v: %v", p, err)
	}

	// Automatic reload charges the saved card off-session once, and the
	// payment's delivery changes nothing more.
	f.setAccount(owner, "reload_enabled = true, reload_threshold_cents = 1000, reload_amount_cents = 2000")
	if n, err := f.billing.Reload(ctx); err != nil || n != 1 {
		t.Fatalf("reload started %d: %v", n, err)
	}
	var reload uuid.UUID
	var status, intent string
	if err := f.pool.QueryRow(ctx, "select id, status, payment_intent_id from credit_purchases where user_id = $1 and kind = 'automatic'", owner).Scan(&reload, &status, &intent); err != nil {
		t.Fatal(err)
	}
	if status != paymentSucceeded {
		t.Fatalf("automatic reload %s", status)
	}
	deliver(stripe.EventTypePaymentIntentSucceeded, intent)
	purchased := func() (n int, amount int64) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, "select count(*), coalesce(sum(amount_nanos), 0)::bigint from credit_lots where user_id = $1 and kind = 'purchased'", owner).Scan(&n, &amount); err != nil {
			t.Fatal(err)
		}
		return n, amount
	}
	if n, amount := purchased(); n != 1 || amount != 20*NanosPerUSD {
		t.Fatalf("reload funded %d lots of %d", n, amount)
	}
	if n, err := f.billing.Reload(ctx); err != nil || n != 0 {
		t.Fatalf("a funded account reloaded again: %d %v", n, err)
	}
	f.setAccount(owner, "reload_enabled = false")

	if _, err := client.V1Refunds.Create(ctx, &stripe.RefundCreateParams{PaymentIntent: stripe.String(intent)}); err != nil {
		t.Fatalf("refund the reload: %v", err)
	}
	if _, err := f.pool.Exec(ctx, "update credit_purchases set next_attempt_at = now() where id = $1", reload); err != nil {
		t.Fatal(err)
	}
	if _, err := f.billing.SweepPurchases(ctx); err != nil {
		t.Fatal(err)
	}
	var reversed int64
	if err := f.pool.QueryRow(ctx, "select reversed_nanos from credit_purchases where id = $1", reload).Scan(&reversed); err != nil || reversed != 20*NanosPerUSD {
		t.Fatalf("the swept refund reversed %d: %v", reversed, err)
	}

	// Plan changes: subscribe, upgrade with proration, schedule a
	// downgrade, cancel it, schedule Free and cancel that.
	type state struct {
		terms     string
		scheduled *string
		credits   int
	}
	read := func() state {
		t.Helper()
		var s state
		if err := f.pool.QueryRow(ctx, `select a.terms_version, a.scheduled_terms_version,
			(select count(*) from credit_lots l where l.user_id = a.user_id and l.kind = 'subscription')
			from billing_accounts a where a.user_id = $1`, owner).Scan(&s.terms, &s.scheduled, &s.credits); err != nil {
			t.Fatal(err)
		}
		return s
	}
	change := func(plan PlanID, terms TermsVersion) state {
		t.Helper()
		if _, err := f.billing.ChangePlan(ctx, owner, apitypes.PlanChangeRequest{Plan: apitypes.PlanId(plan), TermsVersion: apitypes.TermsVersion(terms)}); err != nil {
			t.Fatalf("change to %s: %v", terms, err)
		}
		return read()
	}
	if s := change(PlanTeam, TermsTeam); s.terms != string(TermsTeam) || s.scheduled != nil || s.credits != 1 {
		t.Fatalf("after subscribing: %+v", s)
	}
	_, sub := stripeIDs()
	if sub == nil {
		t.Fatal("no subscription recorded")
	}
	first, err := client.V1Subscriptions.Retrieve(ctx, *sub, nil)
	if err != nil || first.LatestInvoice == nil {
		t.Fatalf("subscription: %v", err)
	}
	deliver(stripe.EventTypeInvoicePaid, first.LatestInvoice.ID)
	if s := read(); s.credits != 1 {
		t.Fatalf("the invoice's delivery granted its credit again: %+v", s)
	}
	if s := change(PlanBusiness, TermsBusiness); s.terms != string(TermsBusiness) || s.scheduled != nil || s.credits != 2 {
		t.Fatalf("after upgrading: %+v", s)
	}
	if s := change(PlanTeam, TermsTeam); s.terms != string(TermsBusiness) || s.scheduled == nil || *s.scheduled != string(TermsTeam) {
		t.Fatalf("after scheduling Team: %+v", s)
	}
	deliver(stripe.EventTypeCustomerSubscriptionUpdated, *sub)
	if s := read(); s.scheduled == nil || *s.scheduled != string(TermsTeam) {
		t.Fatalf("subscription delivery lost the scheduled change: %+v", s)
	}
	if s := change(PlanBusiness, TermsBusiness); s.terms != string(TermsBusiness) || s.scheduled != nil {
		t.Fatalf("after cancelling the scheduled change: %+v", s)
	}
	if s := change(PlanFree, TermsFree); s.terms != string(TermsBusiness) || s.scheduled == nil || *s.scheduled != string(TermsFree) {
		t.Fatalf("after scheduling Free: %+v", s)
	}
	if s := change(PlanBusiness, TermsBusiness); s.scheduled != nil {
		t.Fatalf("after keeping Business: %+v", s)
	}
	if held, err := client.V1Subscriptions.Retrieve(ctx, *sub, nil); err != nil || held.CancelAtPeriodEnd || held.Schedule != nil {
		t.Fatalf("subscription after keeping Business: cancel at end %v, %v", held.CancelAtPeriodEnd, err)
	}

	// The portal shows invoices and the saved card and nothing else.
	portal, err := f.billing.PortalSession(ctx, owner, hosted)
	if err != nil || !strings.HasPrefix(portal, "https://billing.stripe.com/") {
		t.Fatalf("portal %q: %v", portal, err)
	}
	configuration, err := client.V1BillingPortalConfigurations.Retrieve(ctx, f.billing.stripe.portal, nil)
	if err != nil {
		t.Fatal(err)
	}
	if features := configuration.Features; !features.InvoiceHistory.Enabled || !features.PaymentMethodUpdate.Enabled ||
		features.SubscriptionUpdate.Enabled || features.SubscriptionCancel.Enabled {
		t.Fatalf("portal features %+v", features)
	}

	clock, err := client.V1TestHelpersTestClocks.Create(ctx, &stripe.TestHelpersTestClockCreateParams{FrozenTime: stripe.Int64(time.Now().Unix())})
	if err != nil {
		t.Fatalf("create test clock: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := client.V1TestHelpersTestClocks.Delete(cleanup, clock.ID, nil); err != nil {
			t.Errorf("delete test clock %s: %v", clock.ID, err)
		}
	})
	advance := func(to time.Time) {
		t.Helper()
		if _, err := client.V1TestHelpersTestClocks.Advance(ctx, clock.ID, &stripe.TestHelpersTestClockAdvanceParams{FrozenTime: stripe.Int64(to.Unix())}); err != nil {
			t.Fatalf("advance test clock: %v", err)
		}
		testkit.Await(t, "the test clock reaches "+to.String(), func() (stripe.TestHelpersTestClockStatus, bool) {
			c, err := client.V1TestHelpersTestClocks.Retrieve(ctx, clock.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			return c.Status, c.Status == stripe.TestHelpersTestClockStatusReady
		})
	}
	renewer := f.user()
	f.account(renewer)
	renewing, err := client.V1Customers.Create(ctx, &stripe.CustomerCreateParams{
		TestClock: stripe.String(clock.ID), Metadata: map[string]string{"lazycloud_user": renewer.String()},
		PaymentMethod: stripe.String("pm_card_visa"), InvoiceSettings: &stripe.CustomerCreateInvoiceSettingsParams{DefaultPaymentMethod: stripe.String("pm_card_visa")},
	})
	if err != nil {
		t.Fatalf("create clocked customer: %v", err)
	}
	if _, err := f.billing.queries.SetCustomer(ctx, SetCustomerParams{UserID: renewer, Customer: renewing.ID}); err != nil {
		t.Fatal(err)
	}
	f.setAccount(renewer, "payment_method_attached_at = now()")
	if _, err := f.billing.ChangePlan(ctx, renewer, apitypes.PlanChangeRequest{Plan: apitypes.PlanId(PlanTeam), TermsVersion: apitypes.TermsVersion(TermsTeam)}); err != nil {
		t.Fatalf("subscribe the clocked customer: %v", err)
	}
	var subID string
	var periodEnd time.Time
	if err := f.pool.QueryRow(ctx, "select stripe_subscription_id, period_ended_at from billing_accounts where user_id = $1", renewer).Scan(&subID, &periodEnd); err != nil {
		t.Fatal(err)
	}
	periodLots := func() (n int, effective time.Time) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `select count(*), coalesce(max(effective_at), 'epoch') from credit_lots
			where user_id = $1 and kind = 'subscription' and effective_at >= $2`, renewer, periodEnd).Scan(&n, &effective); err != nil {
			t.Fatal(err)
		}
		return n, effective
	}
	advance(periodEnd.Add(5 * time.Minute))
	if err := f.billing.syncSubscription(ctx, subID); err != nil {
		t.Fatal(err)
	}
	renewed, err := client.V1Subscriptions.Retrieve(ctx, subID, nil)
	if err != nil || renewed.LatestInvoice == nil {
		t.Fatalf("renewed subscription: %v", err)
	}
	draft, err := client.V1Invoices.Retrieve(ctx, renewed.LatestInvoice.ID, nil)
	if err != nil || draft.Status != stripe.InvoiceStatusDraft {
		t.Fatalf("the renewal invoice right after the period ended: %v %v", draft.Status, err)
	}
	if n, effective := periodLots(); n != 1 || !effective.Equal(periodEnd) {
		t.Fatalf("the renewed period, its invoice a draft: %d lots from %s, want one from %s", n, effective, periodEnd)
	}
	advance(periodEnd.Add(2 * time.Hour))
	if paid, err := client.V1Invoices.Retrieve(ctx, renewed.LatestInvoice.ID, nil); err != nil || paid.Status != stripe.InvoiceStatusPaid {
		t.Fatalf("the renewal invoice an hour on: %v %v", paid.Status, err)
	}
	if err := f.billing.syncSubscription(ctx, subID); err != nil {
		t.Fatal(err)
	}
	if err := f.billing.creditInvoice(ctx, renewed.LatestInvoice.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := periodLots(); n != 1 {
		t.Fatalf("the paid renewal credited its period %d times", n)
	}
}
