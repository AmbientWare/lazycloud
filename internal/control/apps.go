package control

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/schedules"
)

// AppState is an app's desired state.
type AppState string

const (
	AppActive  AppState = "active"
	AppPaused  AppState = "paused"
	AppDeleted AppState = "deleted"
)

type AppFilter struct {
	State *AppState
	// Search matches part of the app name.
	Search *string
	Scope  identity.AppScope
}

func lowered(term *string) *string {
	if term == nil {
		return nil
	}
	l := strings.ToLower(*term)
	return &l
}

// AppPage is one page of apps by name.
type AppPage struct {
	Apps []apitypes.App
	// Next is the cursor of the following page, or empty on the last one.
	Next string
}

// ListApps returns live apps by name, narrowed by the filter, starting after
// the cursor.
func (c *Control) ListApps(ctx context.Context, workspace identity.WorkspaceID, filter AppFilter, limit int, cursor string) (AppPage, error) {
	after := ""
	if err := apitypes.DecodeCursor(cursor, &after); err != nil {
		return AppPage{}, err
	}
	size := database.PageSize[int](limit)
	params := ListAppsParams{
		WorkspaceID: uuid.UUID(workspace), Search: lowered(filter.Search), After: after, MaxRows: int64(size) + 1,
		Limited: filter.Scope.Limited, Reach: filter.Scope.Names,
	}
	if filter.State != nil {
		s := string(*filter.State)
		params.State = &s
	}
	rows, err := c.queries.ListApps(ctx, params)
	if err != nil {
		return AppPage{}, fmt.Errorf("list apps: %w", err)
	}
	var page AppPage
	rows, more := database.Page(rows, size)
	if more {
		page.Next = apitypes.EncodeCursor(rows[len(rows)-1].Name)
	}
	page.Apps = make([]apitypes.App, len(rows))
	for n, row := range rows {
		page.Apps[n] = appOut(AppViewRow(row))
	}
	return page, nil
}

// GetApp reads an app by name or id. An id finds a deleted app too.
func (c *Control) GetApp(ctx context.Context, workspace identity.WorkspaceID, ref string) (apitypes.App, error) {
	id, err := c.resolveApp(ctx, c.queries, workspace, ref)
	if err != nil {
		return apitypes.App{}, err
	}
	return c.appView(ctx, c.queries, workspace, id)
}

// PauseApp stops admission to every workload of the app. Execution planning
// drains its containers and cancels its queued tasks; running tasks finish.
func (c *Control) PauseApp(ctx context.Context, workspace identity.WorkspaceID, ref string) (apitypes.App, error) {
	return c.setAppState(ctx, workspace, ref, AppPaused)
}

// ResumeApp lets a paused app admit tasks and keep warm containers again.
func (c *Control) ResumeApp(ctx context.Context, workspace identity.WorkspaceID, ref string) (apitypes.App, error) {
	return c.setAppState(ctx, workspace, ref, AppActive)
}

// DeleteApp deletes the app. Execution planning retires every release of it:
// containers stop and queued and running tasks are cancelled. The rows stay
// for task history and the name is free for a new app.
func (c *Control) DeleteApp(ctx context.Context, workspace identity.WorkspaceID, ref string) (apitypes.App, error) {
	return c.setAppState(ctx, workspace, ref, AppDeleted)
}

func (c *Control) setAppState(ctx context.Context, workspace identity.WorkspaceID, ref string, state AppState) (apitypes.App, error) {
	var out apitypes.App
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		id, err := c.resolveApp(ctx, q, workspace, ref)
		if err != nil {
			return err
		}
		app, err := q.LockApp(ctx, LockAppParams{WorkspaceID: uuid.UUID(workspace), ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return apitypes.Missing(ErrNotFound, "app %s", ref)
		}
		if err != nil {
			return fmt.Errorf("lock app: %w", err)
		}
		if AppState(app.State) == AppDeleted {
			return apitypes.Missing(ErrNotFound, "app %s", ref)
		}
		if AppState(app.State) != state {
			if err := q.SetAppState(ctx, SetAppStateParams{ID: id, State: string(state)}); err != nil {
				return fmt.Errorf("set app state: %w", err)
			}
			if err := database.Notify(ctx, tx, database.ChannelExecution, id.String()); err != nil {
				return err
			}
			if err := execution.PodsChanged(ctx, tx, workspace); err != nil {
				return err
			}
		}
		if state == AppDeleted {
			if err := schedules.EndRetired(ctx, tx, id); err != nil {
				return err
			}
		}
		if state == AppActive {
			releases, err := q.ActiveReleasesOfApp(ctx, id)
			if err != nil {
				return fmt.Errorf("list active releases: %w", err)
			}
			if _, err := execution.RetryStarts(ctx, tx, releases); err != nil {
				return err
			}
		}
		out, err = c.appView(ctx, q, workspace, id)
		return err
	})
	if err != nil {
		return apitypes.App{}, fmt.Errorf("set app %s %s: %w", ref, state, err)
	}
	return out, nil
}

func (c *Control) resolveApp(ctx context.Context, q *Queries, workspace identity.WorkspaceID, ref string) (uuid.UUID, error) {
	params := ResolveAppParams{WorkspaceID: uuid.UUID(workspace)}
	if id, err := uuid.Parse(ref); err == nil {
		params.ID = &id
	} else {
		params.Name = &ref
	}
	row, err := q.ResolveApp(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, apitypes.Missing(ErrNotFound, "app %s", ref)
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("find app %s: %w", ref, err)
	}
	if row.System {
		return uuid.Nil, reserved(row.Name)
	}
	return row.ID, nil
}

func (c *Control) appView(ctx context.Context, q *Queries, workspace identity.WorkspaceID, id uuid.UUID) (apitypes.App, error) {
	row, err := q.AppView(ctx, AppViewParams{WorkspaceID: uuid.UUID(workspace), ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return apitypes.App{}, apitypes.Missing(ErrNotFound, "app %s", id)
	}
	if err != nil {
		return apitypes.App{}, fmt.Errorf("read app: %w", err)
	}
	return appOut(row), nil
}

func appOut(row AppViewRow) apitypes.App {
	return apitypes.App{
		Id: row.ID, Name: row.Name, State: apitypes.AppState(row.State), Workloads: int(row.Workloads),
		RunningContainers: int(row.RunningContainers), CreatedAt: row.CreatedAt,
	}
}
