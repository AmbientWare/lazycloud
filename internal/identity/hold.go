package identity

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
)

const (
	accessRecheck = time.Minute
	accessRetry   = time.Second
)

type Hold struct {
	authenticate func(context.Context) (Principal, error)
	end          context.CancelCauseFunc
	watching     sync.WaitGroup
}

func NewHold(ctx context.Context, authenticate func(context.Context) (Principal, error)) (context.Context, *Hold) {
	ctx, end := context.WithCancelCause(ctx)
	return ctx, &Hold{authenticate: authenticate, end: end}
}

func (h *Hold) Release() {
	h.end(nil)
	h.watching.Wait()
}

func (i *Identity) WhileAccessLasts(ctx context.Context, h *Hold, listener *database.Listener, logger *slog.Logger, p Principal, workspace WorkspaceID, required Role, apps ...string) {
	notified, unsubscribe := listener.Notified(ChannelAccess, p.User.String(), workspace.String())
	h.watching.Go(func() {
		defer unsubscribe()
		wait, retry := accessRecheck, accessRetry
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-notified:
			case <-timer.C:
			}
			p, err := h.authenticate(ctx)
			if err == nil {
				var ws Workspace
				if ws, err = i.ReauthorizeWorkspace(ctx, p, workspace, required); err == nil {
					err = ws.Apps.Require(apps...)
				}
			}
			var refusal *apitypes.Error
			switch {
			case err == nil:
				wait, retry = accessRecheck, accessRetry
			case errors.As(err, &refusal):
				h.end(err)
				return
			default:
				if retry == accessRetry && ctx.Err() == nil {
					logger.WarnContext(ctx, "access could not be checked; the request stays open", "workspace", workspace, "error", err)
				}
				wait, retry = retry, min(2*retry, accessRecheck)
			}
			timer.Reset(wait)
		}
	})
}
