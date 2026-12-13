package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
)

// Account is the user's billing account as the dashboard shows it: plan
// and payment standing, effective limits and what the account holds of
// them, credit, the month's usage against its limit, and automatic reload.
func (b *Billing) Account(ctx context.Context, user uuid.UUID) (apitypes.BillingAccount, error) {
	var out apitypes.BillingAccount
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		if err := ensureAccount(ctx, q, user); err != nil {
			return err
		}
		var err error
		out, err = viewAccount(ctx, q, user)
		return err
	})
	if err != nil {
		return apitypes.BillingAccount{}, fmt.Errorf("read billing account: %w", err)
	}
	return out, nil
}

func viewAccount(ctx context.Context, q *Queries, user uuid.UUID) (apitypes.BillingAccount, error) {
	row, err := q.AccountView(ctx, user)
	if err != nil {
		return apitypes.BillingAccount{}, fmt.Errorf("read account: %w", err)
	}
	plan, err := planOfTerms(TermsVersion(row.TermsVersion))
	if err != nil {
		return apitypes.BillingAccount{}, err
	}
	hasCard, complimentary := row.PaymentMethodAttachedAt != nil, row.ComplimentarySince != nil
	entitlements, err := accountEntitlements(plan, hasCard, complimentary)
	if err != nil {
		return apitypes.BillingAccount{}, err
	}
	usage, err := entitlementUsage(ctx, q, user)
	if err != nil {
		return apitypes.BillingAccount{}, err
	}
	balance := row.BalanceNanos
	if !complimentary {
		balance -= row.AccruedNanos
	}
	month := monthStart(row.Now)
	spent := spentThisMonth(row.Now, row.MonthStartedAt, row.MonthSpentNanos, row.AccruedNanos)
	budget := apitypes.UsageBudget{MonthStartedAt: month, MonthEndedAt: month.AddDate(0, 1, 0), SpentNanos: spent, LimitNanos: row.MonthlyUsageLimitNanos}
	if row.MonthlyUsageLimitNanos != nil {
		available := max(0, *row.MonthlyUsageLimitNanos-spent)
		budget.AvailableNanos = &available
	}
	out := apitypes.BillingAccount{
		Status:   apitypes.BillingStatus(row.Status),
		Currency: Currency,
		Plan: apitypes.BillingPlan{
			Id: apitypes.PlanId(plan.ID), Name: plan.Name, TermsVersion: apitypes.TermsVersion(plan.Terms),
			MonthlyNanos: plan.MonthlyNanos, IncludedNanos: plan.IncludedNanos,
			ScheduledChangeAt: row.ScheduledChangeAt, PeriodStartedAt: row.PeriodStartedAt, PeriodEndedAt: row.PeriodEndedAt,
		},
		PortalAvailable:     row.StripeCustomerID != nil,
		PaymentMethodOnFile: hasCard,
		ComplimentarySince:  row.ComplimentarySince,
		Entitlements:        entitlementsOut(entitlements),
		Usage:               usage,
		BalanceNanos:        balance,
		UsageBudget:         budget,
		Preferences: apitypes.BillingPreferences{
			MonthlyUsageLimitNanos: row.MonthlyUsageLimitNanos, ReloadEnabled: row.ReloadEnabled,
			ReloadThresholdCents: int(row.ReloadThresholdCents), ReloadAmountCents: int(row.ReloadAmountCents),
		},
		AutomaticReload: apitypes.AutomaticReload{
			MonthStartedAt: month, MonthEndedAt: month.AddDate(0, 1, 0),
			MonthlyPaymentCommittedCents: row.MonthAutomaticNanos / nanosPerCent,
			PausedPurchaseId:             row.ReloadPausedPurchaseID,
			PendingPurchaseId:            row.PendingPurchaseID,
		},
		PlanChangePending: row.PlanChangePending,
	}
	if row.ScheduledTermsVersion != nil {
		v := apitypes.TermsVersion(*row.ScheduledTermsVersion)
		out.Plan.ScheduledTermsVersion = &v
	}
	if row.ReloadPauseReason != nil {
		reason := apitypes.ReloadPauseReason(*row.ReloadPauseReason)
		out.AutomaticReload.PauseReason = &reason
	}
	lots, err := q.OpenLots(ctx, user)
	if err != nil {
		return apitypes.BillingAccount{}, fmt.Errorf("read credit lots: %w", err)
	}
	out.Credits = []apitypes.BillingCredit{}
	for _, r := range lots {
		l := lot{remaining: r.RemainingNanos, effective: r.EffectiveAt, expires: r.ExpiresAt}
		if l.remaining <= 0 || !l.live(row.Now) {
			continue
		}
		out.Credits = append(out.Credits, apitypes.BillingCredit{
			Kind: apitypes.CreditKind(r.Kind), GrantedNanos: r.GrantedNanos, RemainingNanos: r.RemainingNanos,
			EffectiveAt: r.EffectiveAt, ExpiresAt: r.ExpiresAt,
		})
	}
	return out, nil
}

func spentThisMonth(now, rolledMonth time.Time, rolledSpent, accrued int64) int64 {
	if rolledMonth.Equal(monthStart(now)) {
		return rolledSpent + accrued
	}
	return accrued
}

// entitlementUsage is what the account holds of each limit across every
// workspace it owns.
func entitlementUsage(ctx context.Context, q *Queries, user uuid.UUID) (apitypes.EntitlementUsage, error) {
	live, err := q.OwnerLiveContainers(ctx, user)
	if err != nil {
		return apitypes.EntitlementUsage{}, fmt.Errorf("count live containers: %w", err)
	}
	workspaces, err := q.OwnedWorkspaceCount(ctx, user)
	if err != nil {
		return apitypes.EntitlementUsage{}, fmt.Errorf("count workspaces: %w", err)
	}
	members, err := q.OwnerMemberCount(ctx, user)
	if err != nil {
		return apitypes.EntitlementUsage{}, fmt.Errorf("count members: %w", err)
	}
	connections, err := q.ConnectedCloudCount(ctx, user)
	if err != nil {
		return apitypes.EntitlementUsage{}, fmt.Errorf("count connected clouds: %w", err)
	}
	domains, err := q.CustomDomainCount(ctx, user)
	if err != nil {
		return apitypes.EntitlementUsage{}, fmt.Errorf("count custom domains: %w", err)
	}
	return apitypes.EntitlementUsage{
		ConcurrentCpuContainers: int(live.CpuContainers), ConcurrentGpus: int(live.Gpus),
		Workspaces: int(workspaces), Members: int(members), ConnectedClouds: int(connections), CustomDomains: int(domains),
	}, nil
}

// SetPreferences sets the monthly usage limit and automatic reload.
// Turning reload on needs a saved card.
func (b *Billing) SetPreferences(ctx context.Context, user uuid.UUID, p apitypes.BillingPreferences) (apitypes.BillingAccount, error) {
	return b.changeAccount(ctx, user, "set billing preferences", func(q *Queries, account LockAccountRow) error {
		if p.ReloadEnabled && account.PaymentMethodAttachedAt == nil {
			return &apitypes.Error{Code: apitypes.PaymentRequired, Message: "add a payment method before turning on automatic reload"}
		}
		if err := q.SetPreferences(ctx, SetPreferencesParams{
			UserID: user, MonthlyUsageLimitNanos: p.MonthlyUsageLimitNanos, ReloadEnabled: p.ReloadEnabled,
			ReloadThresholdCents: arith.ClampInt32(p.ReloadThresholdCents), ReloadAmountCents: arith.ClampInt32(p.ReloadAmountCents),
		}); err != nil {
			return fmt.Errorf("set preferences: %w", err)
		}
		return nil
	})
}

// ResumeReload resumes automatic reload after a declined or unauthenticated
// payment. The next reload pass charges the card on file again.
func (b *Billing) ResumeReload(ctx context.Context, user uuid.UUID) (apitypes.BillingAccount, error) {
	return b.changeAccount(ctx, user, "resume automatic reload", func(q *Queries, account LockAccountRow) error {
		if account.PaymentMethodAttachedAt == nil {
			return &apitypes.Error{Code: apitypes.PaymentRequired, Message: "add a payment method before resuming automatic reload"}
		}
		if err := q.ResumeReload(ctx, user); err != nil {
			return fmt.Errorf("resume reload: %w", err)
		}
		return nil
	})
}

func (b *Billing) changeAccount(ctx context.Context, user uuid.UUID, what string, change func(*Queries, LockAccountRow) error) (apitypes.BillingAccount, error) {
	var out apitypes.BillingAccount
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		account, err := lockedAccount(ctx, q, user)
		if err != nil {
			return err
		}
		if err := change(q, account); err != nil {
			return err
		}
		out, err = viewAccount(ctx, q, user)
		return err
	})
	if err != nil {
		return apitypes.BillingAccount{}, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

func lockedAccount(ctx context.Context, q *Queries, user uuid.UUID) (LockAccountRow, error) {
	if err := ensureAccount(ctx, q, user); err != nil {
		return LockAccountRow{}, err
	}
	account, err := q.LockAccount(ctx, user)
	if err != nil {
		return LockAccountRow{}, fmt.Errorf("lock account: %w", err)
	}
	return account, nil
}
