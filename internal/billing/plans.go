package billing

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stripe/stripe-go/v87"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/rootdisk"
)

const (
	changeApplied = "applied"
	changeFailed  = "failed"
	// planChangeWindow is how long a change whose outcome Stripe never
	// confirmed is retried under its idempotency keys.
	planChangeWindow = 20 * time.Hour
	planChangeBatch  = 20
	statusActive     = "active"
)

type planChange struct {
	id        uuid.UUID
	user      uuid.UUID
	to        TermsVersion
	attempts  int32
	createdAt time.Time
}

// ChangePlan moves the account onto the published terms req names. A
// dearer plan applies now and charges the prorated difference; a cheaper
// one, Free included, applies at renewal; the current terms cancel a
// scheduled change. The change row is committed before Stripe is called and
// keys every call, and an answer that never arrives leaves it open for the
// settler.
func (b *Billing) ChangePlan(ctx context.Context, user uuid.UUID, req apitypes.PlanChangeRequest) (apitypes.BillingAccount, error) {
	if _, err := b.payments(); err != nil {
		return apitypes.BillingAccount{}, err
	}
	target, err := planOfTerms(TermsVersion(req.TermsVersion))
	if err != nil || target.ID != PlanID(req.Plan) {
		return apitypes.BillingAccount{}, apitypes.Invalid("these terms are not the published terms of that plan")
	}
	var change *planChange
	err = pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		account, err := lockedAccount(ctx, q, user)
		if err != nil {
			return err
		}
		if account.ComplimentarySince != nil {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "this account's usage is complimentary; it holds no plan to change"}
		}
		current, err := planOfTerms(TermsVersion(account.TermsVersion))
		if err != nil {
			return err
		}
		if current.Terms == target.Terms && account.ScheduledTermsVersion == nil {
			return nil
		}
		if current.Terms != target.Terms {
			if target.MonthlyNanos > current.MonthlyNanos && account.PaymentMethodAttachedAt == nil {
				return &apitypes.Error{Code: apitypes.PaymentRequired, Message: "add a payment method before upgrading your subscription"}
			}
			if err := planFits(ctx, q, user, target, account.PaymentMethodAttachedAt != nil); err != nil {
				return err
			}
		}
		row, err := q.InsertPlanChange(ctx, InsertPlanChangeParams{UserID: user, FromTerms: account.TermsVersion, ToTerms: string(target.Terms)})
		if database.IsUniqueViolation(err) {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "a plan change for this account is already being settled"}
		}
		if err != nil {
			return fmt.Errorf("insert plan change: %w", err)
		}
		change = &planChange{id: row.ID, user: user, to: target.Terms, attempts: row.Attempts, createdAt: row.CreatedAt}
		return nil
	})
	if err != nil {
		return apitypes.BillingAccount{}, fmt.Errorf("change plan: %w", err)
	}
	if change != nil {
		if err := b.settlePlanChange(ctx, *change); err != nil {
			return apitypes.BillingAccount{}, err
		}
	}
	return b.Account(ctx, user)
}

// planFits refuses a change onto terms whose limits the account already
// exceeds, naming what has to go first.
func planFits(ctx context.Context, q *Queries, user uuid.UUID, target Plan, hasCard bool) error {
	e, err := accountEntitlements(target, hasCard, false)
	if err != nil {
		return err
	}
	var violations []string
	workspaces, err := q.OwnedWorkspaceCount(ctx, user)
	if err != nil {
		return fmt.Errorf("count workspaces: %w", err)
	}
	if !e.MaxWorkspaces.Unlimited && int(workspaces) > e.MaxWorkspaces.Max {
		violations = append(violations, fmt.Sprintf("%d workspaces (limit %d)", workspaces, e.MaxWorkspaces.Max))
	}
	members, err := q.OwnerMemberCount(ctx, user)
	if err != nil {
		return fmt.Errorf("count members: %w", err)
	}
	if !e.ExtraMembers && int(members) > e.MaxMembers {
		violations = append(violations, fmt.Sprintf("%d members (limit %d)", members, e.MaxMembers))
	}
	if !e.ConnectedCloud {
		connections, err := q.ConnectedCloudCount(ctx, user)
		if err != nil {
			return fmt.Errorf("count connected clouds: %w", err)
		}
		if connections > 0 {
			violations = append(violations, "a connected cloud account, which the plan does not include")
		}
	}
	if !e.CustomDomains {
		domains, err := q.CustomDomainCount(ctx, user)
		if err != nil {
			return fmt.Errorf("count custom domains: %w", err)
		}
		if domains > 0 {
			violations = append(violations, fmt.Sprintf("%d custom domains, which the plan does not include", domains))
		}
	}
	if !e.RegionSelection {
		pinned, err := q.OwnerPinnedWorkloads(ctx, user)
		if err != nil {
			return fmt.Errorf("count pinned workloads: %w", err)
		}
		if pinned > 0 {
			violations = append(violations, fmt.Sprintf("%d workloads placed in a chosen region or availability zone, which the plan does not include", pinned))
		}
	}
	owned, err := q.OwnedWorkspaces(ctx, user)
	if err != nil {
		return fmt.Errorf("list owned workspaces: %w", err)
	}
	for _, ws := range owned {
		held, err := q.WorkspaceDeclaredStorage(ctx, WorkspaceDeclaredStorageParams{WorkspaceID: ws.ID})
		if err != nil {
			return fmt.Errorf("read declared storage: %w", err)
		}
		if declared := held.DiskBytes + held.VolumeBytes; !e.holdsDisk(declared) {
			violations = append(violations, fmt.Sprintf("%s GiB of disks, those of databases included, in workspace %s (limit %d GiB)",
				rootdisk.GiB(declared), ws.Name, e.MaxWorkspaceDiskGiB))
		}
	}
	floors, err := readHeldWarmFloors(ctx, q, HeldWarmFloorsParams{UserID: user})
	if err != nil {
		return err
	}
	for p, held := range floors {
		if limit := e.poolLimit(p); held > limit {
			violations = append(violations, fmt.Sprintf("warm minimums of %d %s (limit %d)", held, poolUnit(p), limit))
		}
	}
	if len(violations) > 0 {
		return &apitypes.Error{Code: apitypes.Conflict, Message: "this account cannot move to the requested plan while it has " + strings.Join(violations, ", ")}
	}
	return nil
}

// settlePlanChange makes the Stripe calls of one claimed change and records
// the outcome: applied with the subscription Stripe now holds, failed when
// Stripe refused it, or left open to retry when nobody knows.
func (b *Billing) settlePlanChange(ctx context.Context, change planChange) error {
	sub, err := b.applyPlanChange(ctx, change)
	if se, ok := refusal(err); ok {
		message := se.Msg
		if message == "" {
			message = "Stripe refused the change"
		}
		if ferr := b.queries.FinishPlanChange(ctx, FinishPlanChangeParams{ID: change.id, State: changeFailed, Error: database.Truncate(message, maxError)}); ferr != nil {
			return fmt.Errorf("record refused plan change: %w", ferr)
		}
		if se.Type == stripe.ErrorTypeCard {
			return &apitypes.Error{Code: apitypes.PaymentRequired, Message: "your payment method was declined: " + message}
		}
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the plan change was refused: " + message}
	}
	if err != nil {
		if time.Since(change.createdAt) > planChangeWindow {
			if ferr := b.queries.FinishPlanChange(ctx, FinishPlanChangeParams{ID: change.id, State: changeFailed, Error: database.Truncate(err.Error(), maxError)}); ferr != nil {
				return fmt.Errorf("abandon plan change: %w", ferr)
			}
			b.logger.ErrorContext(ctx, "plan change abandoned", "plan_change_id", change.id, "user_id", change.user, "error", err)
			return nil
		}
		b.logger.WarnContext(ctx, "plan change undecided", "plan_change_id", change.id, "attempt", change.attempts, "error", err)
		next := time.Now().Add(arith.Doubled(30*time.Second, 30*time.Minute, int(change.attempts)))
		if rerr := b.queries.RetryPlanChange(ctx, RetryPlanChangeParams{ID: change.id, NextAttemptAt: next, Error: database.Truncate(err.Error(), maxError)}); rerr != nil {
			return fmt.Errorf("defer plan change: %w", rerr)
		}
		return nil
	}
	err = pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		if sub != nil {
			if err := applySubscription(ctx, q, change.user, *sub); err != nil {
				return err
			}
		}
		return q.FinishPlanChange(ctx, FinishPlanChangeParams{ID: change.id, State: changeApplied})
	})
	if err != nil {
		return fmt.Errorf("record plan change: %w", err)
	}
	if sub != nil && sub.invoice != "" {
		if err := b.creditInvoice(ctx, sub.invoice); err != nil {
			b.logger.WarnContext(ctx, "subscription credit waits for Stripe's delivery", "invoice", sub.invoice, "error", err)
		}
	}
	return nil
}

// applyPlanChange decides the calls from what Stripe holds now, so a retry
// after a crash repeats only what is missing, under the same keys.
func (b *Billing) applyPlanChange(ctx context.Context, change planChange) (*subscription, error) {
	s, err := b.payments()
	if err != nil {
		return nil, err
	}
	ids, err := b.queries.StripeIdentity(ctx, change.user)
	if err != nil {
		return nil, fmt.Errorf("read stripe identity: %w", err)
	}
	key := "plan-change-" + change.id.String()
	target, err := planOfTerms(change.to)
	if err != nil {
		return nil, err
	}
	if ids.StripeSubscriptionID == nil {
		if change.to == TermsFree {
			return nil, nil
		}
		if ids.StripeCustomerID == nil {
			return nil, &apitypes.Error{Code: apitypes.Conflict, Message: "the account has no payment method"}
		}
		sub, err := s.subscribe(ctx, *ids.StripeCustomerID, change.to, key)
		return &sub, err
	}
	current, err := s.subscription(ctx, *ids.StripeSubscriptionID)
	if err != nil {
		return nil, err
	}
	held, err := planOfTerms(current.terms)
	if err != nil {
		return nil, err
	}
	var sub subscription
	switch {
	case current.terms == change.to:
		sub, err = s.keep(ctx, current, key)
	case target.MonthlyNanos > held.MonthlyNanos:
		sub, err = s.upgrade(ctx, current, change.to, key)
	default:
		sub, err = s.scheduleDowngrade(ctx, current, change.to, key)
	}
	return &sub, err
}

// SettlePlanChanges retries open plan changes whose request died or whose
// outcome was unknown.
func (b *Billing) SettlePlanChanges(ctx context.Context) (int, error) {
	if b.stripe == nil {
		return 0, nil
	}
	rows, err := b.queries.ClaimPlanChanges(ctx, planChangeBatch)
	if err != nil {
		return 0, fmt.Errorf("claim plan changes: %w", err)
	}
	for _, row := range rows {
		change := planChange{id: row.ID, user: row.UserID, to: TermsVersion(row.ToTerms), attempts: row.Attempts, createdAt: row.CreatedAt}
		if err := b.settlePlanChange(ctx, change); err != nil {
			if code := apitypes.CodeOf(err); code != apitypes.PaymentRequired && code != apitypes.Conflict {
				return 0, err
			}
		}
	}
	return len(rows), nil
}

// applySubscription records the state a Stripe subscription implies, under
// the account lock. A delivery about a subscription the account no longer
// holds changes nothing.
func applySubscription(ctx context.Context, q *Queries, user uuid.UUID, sub subscription) error {
	held, err := q.LockSubscriber(ctx, user)
	if err != nil {
		return fmt.Errorf("lock subscriber: %w", err)
	}
	if held != nil && *held != sub.id {
		return nil
	}
	params := SetSubscriptionParams{UserID: user, Status: statusActive}
	switch sub.status {
	case stripe.SubscriptionStatusCanceled, stripe.SubscriptionStatusIncompleteExpired:
		params.TermsVersion = string(TermsFree)
	case stripe.SubscriptionStatusActive, stripe.SubscriptionStatusTrialing,
		stripe.SubscriptionStatusPastDue, stripe.SubscriptionStatusUnpaid,
		stripe.SubscriptionStatusIncomplete, stripe.SubscriptionStatusPaused:
		params.TermsVersion, params.SubscriptionID = string(sub.terms), &sub.id
		params.PeriodStartedAt, params.PeriodEndedAt = &sub.periodStart, &sub.periodEnd
		if sub.scheduled != nil {
			v := string(*sub.scheduled)
			params.ScheduledTermsVersion, params.ScheduledChangeAt = &v, sub.scheduledAt
		}
		if sub.status != stripe.SubscriptionStatusActive && sub.status != stripe.SubscriptionStatusTrialing {
			params.Status = statusPastDue
		}
		if err := periodCredit(ctx, q, user, sub, params.Status == statusActive); err != nil {
			return err
		}
	default:
		return fmt.Errorf("subscription %s has status %q", sub.id, sub.status)
	}
	if err := q.SetSubscription(ctx, params); err != nil {
		return fmt.Errorf("record subscription: %w", err)
	}
	return nil
}

// periodCredit holds the plan's included credit for the subscription's
// current period from the moment Stripe reports the period, which at a
// renewal is when the last one ends and an hour before Stripe charges its
// invoice, so the account is never without it. While the subscription is
// not in good standing the credit is withheld; it is restored once it is.
func periodCredit(ctx context.Context, q *Queries, user uuid.UUID, sub subscription, held bool) error {
	plan, err := planOfTerms(sub.terms)
	if err != nil {
		return err
	}
	if plan.IncludedNanos == 0 {
		return nil
	}
	end := sub.periodEnd
	lot, err := addCredit(ctx, q, creditGrant{
		user: user, kind: kindSubscription, source: fmt.Sprintf("period:%s:%d", sub.id, sub.periodStart.Unix()),
		amount: plan.IncludedNanos, effective: sub.periodStart, expires: &end,
	})
	if err != nil {
		return err
	}
	var withheld int64
	if !held {
		withheld = plan.IncludedNanos
	}
	if err := q.ReverseCredit(ctx, ReverseCreditParams{ID: lot, ReversedNanos: withheld}); err != nil {
		return fmt.Errorf("hold period credit: %w", err)
	}
	return nil
}

// syncSubscription reads a subscription from Stripe and records it on the
// account its customer belongs to.
func (b *Billing) syncSubscription(ctx context.Context, id string) error {
	s, err := b.payments()
	if err != nil {
		return err
	}
	sub, err := s.subscription(ctx, id)
	if err != nil {
		return err
	}
	user, ok, err := b.accountOf(ctx, sub.customer)
	if err != nil || !ok {
		return err
	}
	err = pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		return applySubscription(ctx, b.queries.WithTx(tx), user, sub)
	})
	if err != nil {
		return fmt.Errorf("sync subscription %s: %w", id, err)
	}
	return nil
}

func (b *Billing) creditInvoice(ctx context.Context, id string) error {
	s, err := b.payments()
	if err != nil {
		return err
	}
	inv, err := s.invoice(ctx, id)
	if err != nil {
		return err
	}
	if !inv.paid || inv.subscription == "" {
		return nil
	}
	user, ok, err := b.accountOf(ctx, inv.customer)
	if err != nil || !ok {
		return err
	}
	sub, err := s.subscription(ctx, inv.subscription)
	if err != nil {
		return err
	}
	amount, effective, ok := includedCredit(inv, sub.periodStart, sub.periodEnd)
	if !ok {
		return nil
	}
	expires := sub.periodEnd
	err = pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		_, err := addCredit(ctx, b.queries.WithTx(tx), creditGrant{
			user: user, kind: kindSubscription, source: "invoice:" + inv.id, amount: amount, effective: effective, expires: &expires,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("grant subscription credit: %w", err)
	}
	return nil
}

// includedCredit is the usage credit an invoice's prorated lines for the
// period [start, end) bought: a line for the new plan grants its share of
// the period, capped by its share of the price, from when it was paid; an
// unused-time line takes back the old plan's share.
func includedCredit(inv invoice, start, end time.Time) (int64, time.Time, bool) {
	duration := end.Sub(start).Microseconds()
	if duration <= 0 {
		return 0, time.Time{}, false
	}
	included := new(big.Rat)
	var effective time.Time
	positive := false
	for _, line := range inv.lines {
		if !line.proration || !line.periodEnd.Equal(end) || line.periodStart.Before(start) {
			continue
		}
		plan, err := planOfTerms(line.terms)
		if err != nil || plan.MonthlyNanos == 0 {
			continue
		}
		share := big.NewRat(line.periodEnd.Sub(line.periodStart).Microseconds(), duration)
		switch {
		case line.amount > 0:
			if paid := big.NewRat(line.amount*nanosPerCent, plan.MonthlyNanos); paid.Cmp(share) < 0 {
				share = paid
			}
			included.Add(included, new(big.Rat).Mul(share, new(big.Rat).SetInt64(plan.IncludedNanos)))
			at := pick.Later(line.periodStart, inv.paidAt)
			if !positive || at.After(effective) {
				effective = at
			}
			positive = true
		case line.amount < 0:
			included.Sub(included, new(big.Rat).Mul(share, new(big.Rat).SetInt64(plan.IncludedNanos)))
		}
	}
	if !positive || included.Sign() <= 0 || !effective.Before(end) {
		return 0, time.Time{}, false
	}
	amount := new(big.Int).Quo(included.Num(), included.Denom())
	if amount.Sign() <= 0 {
		return 0, time.Time{}, false
	}
	return amount.Int64(), effective, true
}
