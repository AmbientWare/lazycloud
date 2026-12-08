package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type billingLoops struct {
	billing   *billing.Billing
	execution *execution.Execution
	storage   *storage.Storage
	databases *databases.Databases
	logger    *slog.Logger
}

func newBilling(pool, session *pgxpool.Pool, logger *slog.Logger) *billing.Billing {
	cfg := billing.ConfigFromEnv("", session)
	if cfg.Stripe.SecretKey == "" {
		logger.Warn("payments are off: set LAZYCLOUD_STRIPE_API_KEY; usage is metered against credit only")
	}
	return billing.NewBilling(pool, cfg, logger)
}

func (b *billingLoops) loops(t ticks) []loop {
	return []loop{
		{name: "metering", cadence: cadence{every: t.metering}, pass: func(ctx context.Context) bool { b.meter(ctx); return false }},
		{name: "payments", cadence: cadence{every: t.payments}, pass: steps(b.logger,
			step{what: "stripe deliveries", do: discardNoLogger(b.billing.ProcessEvents)},
			step{what: "credit purchases", do: discardNoLogger(b.billing.SweepPurchases)},
			step{what: "plan changes", do: discardNoLogger(b.billing.SettlePlanChanges)})},
		{name: "retention", cadence: cadence{every: t.retention}, pass: func(ctx context.Context) bool { b.retain(ctx); return false }},
	}
}

func (b *billingLoops) retain(ctx context.Context) {
	if _, err := b.billing.SweepRetention(ctx); err != nil {
		b.logger.ErrorContext(ctx, "unfunded retention", "error", err)
	}
	expired, err := b.billing.ExpiredUnfunded(ctx)
	if err != nil {
		b.logger.ErrorContext(ctx, "expired retention", "error", err)
	}
	for _, account := range expired {
		remaining := false
		for _, ws := range account.Workspaces {
			engines, err := b.databases.DeleteUnfundedDatabases(ctx, identity.WorkspaceID(ws))
			if err != nil {
				b.logger.ErrorContext(ctx, "delete unfunded databases", "workspace_id", ws, "error", err)
				remaining = true
				continue
			}
			deleted, err := b.storage.DeleteUnfunded(ctx, identity.WorkspaceID(ws))
			deleted += engines
			if err != nil {
				b.logger.ErrorContext(ctx, "delete unfunded data", "workspace_id", ws, "error", err)
				remaining = true
				continue
			}
			if deleted > 0 {
				remaining = true
				b.logger.WarnContext(ctx, "deleted unfunded data", "user_id", account.User, "workspace_id", ws, "items", deleted)
			}
		}
		if !remaining {
			if err := b.billing.EndRetention(ctx, account.User); err != nil {
				b.logger.ErrorContext(ctx, "end retention", "user_id", account.User, "error", err)
			}
		}
	}
}

func (b *billingLoops) meter(ctx context.Context) {
	if _, err := b.billing.Meter(ctx); err != nil {
		b.logger.ErrorContext(ctx, "metering pass", "error", err)
	}
	var rollupErr error
	for {
		result, err := b.billing.Rollup(ctx)
		if err != nil {
			rollupErr = err
			b.logger.ErrorContext(ctx, "balance rollup", "error", err)
		}
		if err != nil || !result.More {
			break
		}
	}
	unfunded, err := b.billing.UnfundedAccounts(ctx)
	if err != nil {
		b.logger.ErrorContext(ctx, "unfunded accounts", "error", err)
	}
	for _, account := range unfunded {
		for _, ws := range account.Workspaces {
			stopped, err := b.execution.StopUnfunded(ctx, identity.WorkspaceID(ws), account.Reason)
			if err != nil {
				b.logger.ErrorContext(ctx, "stop unfunded containers", "user_id", account.User, "workspace_id", ws, "error", err)
				continue
			}
			if stopped > 0 {
				b.logger.WarnContext(ctx, "stopped unfunded containers", "user_id", account.User, "workspace_id", ws,
					"count", stopped, "reason", account.Reason)
			}
		}
	}
	if rollupErr != nil {
		return
	}
	if _, err := b.billing.Reload(ctx); err != nil {
		b.logger.ErrorContext(ctx, "automatic reload", "error", err)
	}
}
