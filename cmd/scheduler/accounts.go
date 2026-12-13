package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

const deletionBatch = 20

type accountLoops struct {
	identity      *identity.Identity
	notifications *notifications.Notifications
	execution     *execution.Execution
	images        *images.Images
	storage       *storage.Storage
	billing       *billing.Billing
	databases     *databases.Databases
	deliver       bool
	emailWake     <-chan struct{}
	deletionWake  <-chan struct{}
	logger        *slog.Logger
}

func newAccountLoops(pool *pgxpool.Pool, exec *execution.Execution, im *images.Images, store *storage.Storage, bill *billing.Billing, managed *databases.Databases, listener *database.Listener, logger *slog.Logger) (*accountLoops, func()) {
	var sender *notifications.Resend
	if key := os.Getenv("LAZYCLOUD_RESEND_API_KEY"); key != "" {
		from := os.Getenv("LAZYCLOUD_RESEND_FROM")
		if from == "" {
			from = "LazyCloud <noreply@lazycloud.dev>"
		}
		sender = notifications.NewResend(notifications.ResendConfig{APIURL: notifications.ResendAPIURL, APIKey: key, From: from})
	} else {
		logger.Warn("email delivery is off: set LAZYCLOUD_RESEND_API_KEY; invitation emails stay queued")
	}
	emailWake, cancelEmail := listener.Subscribe(notifications.Channel, "")
	deletionWake, cancelDeletion := listener.Subscribe(identity.ChannelWorkspace, "")
	loops := &accountLoops{
		identity:      identity.NewIdentity(pool, identity.Config{}),
		notifications: notifications.NewNotifications(pool, sender, logger),
		execution:     exec,
		images:        im,
		storage:       store,
		billing:       bill,
		databases:     managed,
		deliver:       sender != nil,
		emailWake:     emailWake,
		deletionWake:  deletionWake,
		logger:        logger,
	}
	return loops, func() { cancelEmail(); cancelDeletion() }
}

func (a *accountLoops) loops(t ticks) []loop {
	out := []loop{
		{name: "housekeeping", cadence: cadence{every: t.housekeeping}, watch: tracked, pass: steps(a.logger,
			step{what: "identity housekeeping", do: a.identity.Housekeeping},
			step{what: "email purge", do: discardNoLogger(a.notifications.Purge)})},
		{name: "workspace deletion", cadence: cadence{every: t.deletion, quiet: true}, wake: a.deletionWake, watch: tracked, pass: a.deleteWorkspaces},
	}
	if a.deliver {
		out = append(out, loop{name: "email delivery", cadence: cadence{every: t.email}, wake: a.emailWake, watch: tracked, pass: func(ctx context.Context) bool {
			result, err := a.notifications.Deliver(ctx)
			if err != nil {
				a.logger.ErrorContext(ctx, "email delivery pass", "error", err)
			}
			return result.More
		}})
	}
	return out
}

func (a *accountLoops) deleteWorkspaces(ctx context.Context) (more bool) {
	deleting, err := a.identity.DeletingWorkspaces(ctx, deletionBatch)
	if err != nil {
		a.logger.ErrorContext(ctx, "list deleting workspaces", "error", err)
		return false
	}
	for _, ws := range deleting {
		progressed(ctx)
		if err := a.images.ReleaseWorkspace(ctx, ws.ID); err != nil {
			a.logger.ErrorContext(ctx, "release workspace builds", "workspace", ws.Name, "error", err)
			continue
		}
		if _, err := a.databases.DeleteWorkspaceDatabases(ctx, ws.ID); err != nil {
			a.logger.ErrorContext(ctx, "delete workspace databases", "workspace", ws.Name, "error", err)
			continue
		}
		live, err := a.execution.StopWorkspace(ctx, ws.ID)
		if err != nil {
			a.logger.ErrorContext(ctx, "stop workspace", "workspace", ws.Name, "error", err)
			continue
		}
		if live > 0 {
			continue
		}
		billed, err := a.billing.WorkspaceBilled(ctx, uuid.UUID(ws.ID))
		if err != nil {
			a.logger.ErrorContext(ctx, "read workspace billing", "workspace", ws.Name, "error", err)
			continue
		}
		if !billed {
			continue
		}
		progress, err := a.storage.DeleteWorkspaceStorage(ctx, a.logger, ws.ID)
		if err != nil {
			a.logger.ErrorContext(ctx, "delete workspace storage", "workspace", ws.Name, "error", err)
			continue
		}
		switch progress {
		case storage.DeletionMore:
			more = true
			continue
		case storage.DeletionWaiting:
			continue
		case storage.DeletionDone:
		}
		if err := a.images.DeleteWorkspaceImages(ctx, ws.ID); err != nil {
			a.logger.ErrorContext(ctx, "delete workspace images", "workspace", ws.Name, "error", err)
			continue
		}
		removed, err := a.identity.FinishWorkspaceDeletion(ctx, ws.ID)
		if err != nil {
			a.logger.ErrorContext(ctx, "remove workspace", "workspace", ws.Name, "error", err)
			continue
		}
		if !removed {
			continue
		}
		a.logger.InfoContext(ctx, "workspace deleted", "workspace", ws.Name, "workspace_id", ws.ID.String(),
			"seconds", time.Since(ws.RequestedAt).Seconds())
	}
	return more
}
