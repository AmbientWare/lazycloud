package control

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/schedules"
)

type WorkloadID uuid.UUID

// WorkloadRef addresses a live workload by app, kind and name.
type WorkloadRef struct {
	App  string
	Kind apitypes.WorkloadKind
	Name string
}

// WorkloadState is a workload's desired state.
type WorkloadState string

const (
	WorkloadActive  WorkloadState = "active"
	WorkloadStopped WorkloadState = "stopped"
	WorkloadDeleted WorkloadState = "deleted"
)

// ErrVersionNotFound means the workload has no deployed version with that
// number.
var ErrVersionNotFound = errors.New("no such version")

func versionNotFound(version *int) error {
	message := "the workload has no active version"
	if version != nil {
		message = fmt.Sprintf("the workload has no version %d", *version)
	}
	return fmt.Errorf("%w: %w", ErrVersionNotFound, &apitypes.Error{Code: apitypes.NotFound, Message: message})
}

type WorkloadFilter struct {
	App  *string
	Kind *apitypes.WorkloadKind
	Name *string
	ID   *uuid.UUID
	// Search matches part of the app or workload name.
	Search *string
	Scope  identity.AppScope
}

type DeployedWorkload struct {
	apitypes.Workload
	Spec apitypes.WorkloadSpec
}

// WorkloadPage is one page of deployed workloads by app, name and kind.
type WorkloadPage struct {
	Workloads []DeployedWorkload
	Next      string
}

// ListWorkloads returns deployed workloads of live apps by app, name and
// kind.
func (c *Control) ListWorkloads(ctx context.Context, workspace identity.WorkspaceID, filter WorkloadFilter, limit int, cursor string) (WorkloadPage, error) {
	var after workloadCursor
	if err := apitypes.DecodeCursor(cursor, &after); err != nil {
		return WorkloadPage{}, err
	}
	size := database.PageSize[int](limit)
	rows, err := c.queries.ListWorkloads(ctx, ListWorkloadsParams{
		WorkspaceID: uuid.UUID(workspace), App: filter.App, Kind: (*string)(filter.Kind), Name: filter.Name, ID: filter.ID,
		Search: lowered(filter.Search), AfterApp: after.App, AfterName: after.Name, AfterKind: after.Kind, MaxRows: int64(size) + 1,
		Limited: filter.Scope.Limited, Reach: filter.Scope.Names,
	})
	if err != nil {
		return WorkloadPage{}, fmt.Errorf("list workloads: %w", err)
	}
	var page WorkloadPage
	rows, more := database.Page(rows, size)
	if more {
		last := rows[len(rows)-1]
		page.Next = apitypes.EncodeCursor(workloadCursor{App: last.AppName, Name: last.Name, Kind: last.Kind})
	}
	page.Workloads = make([]DeployedWorkload, len(rows))
	for n, row := range rows {
		release := row.ReleaseID
		deployed := row.DeployedAt
		page.Workloads[n] = workloadOut(WorkloadViewRow{
			ID: row.ID, AppName: row.AppName, Name: row.Name, Kind: row.Kind, DesiredState: row.DesiredState,
			AppState: row.AppState, Version: row.Version, ReleaseID: &release, CreatedAt: row.CreatedAt, DeployedAt: &deployed,
			RunningContainers: row.RunningContainers, Spec: row.Spec,
		})
	}
	return page, nil
}

type workloadCursor struct {
	App  string `json:"a"`
	Name string `json:"n"`
	Kind string `json:"k"`
}

// FindWorkload resolves a live workload of a live app.
func (c *Control) FindWorkload(ctx context.Context, workspace identity.WorkspaceID, ref WorkloadRef) (WorkloadID, error) {
	row, err := c.queries.FindWorkload(ctx, FindWorkloadParams{
		WorkspaceID: uuid.UUID(workspace), AppName: ref.App, Kind: string(ref.Kind), Name: ref.Name,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return WorkloadID{}, apitypes.Missing(ErrNotFound, "%s %s of app %s", ref.Kind, ref.Name, ref.App)
	}
	if err != nil {
		return WorkloadID{}, fmt.Errorf("find workload: %w", err)
	}
	if row.System {
		return WorkloadID{}, reserved(ref.App)
	}
	return WorkloadID(row.ID), nil
}

// GetWorkload reads a workload, deleted ones included.
func (c *Control) GetWorkload(ctx context.Context, workspace identity.WorkspaceID, id WorkloadID) (DeployedWorkload, error) {
	return c.workloadView(ctx, c.queries, workspace, id)
}

// Release reads the release the workload's active version runs, or the one
// of version; ErrVersionNotFound when there is none.
func (c *Control) Release(ctx context.Context, workspace identity.WorkspaceID, id WorkloadID, version *int) (apitypes.Release, error) {
	return readRelease(ctx, c.queries, workspace, id, version)
}

func readRelease(ctx context.Context, q *Queries, workspace identity.WorkspaceID, id WorkloadID, version *int) (apitypes.Release, error) {
	params := WorkloadReleaseParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)}
	if version != nil {
		if *version < 1 || *version > math.MaxInt32 {
			return apitypes.Release{}, versionNotFound(version)
		}
		params.Version = new(int32(*version))
	}
	row, err := q.WorkloadRelease(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return apitypes.Release{}, versionNotFound(version)
	}
	if err != nil {
		return apitypes.Release{}, fmt.Errorf("read release: %w", err)
	}
	return apitypes.Release{Id: row.ID, Name: row.Name, Version: database.IntOf(row.Version), CreatedAt: row.CreatedAt, Spec: row.Spec}, nil
}

func CallSpec(s apitypes.WorkloadSpec) apitypes.WorkloadSpec {
	return apitypes.WorkloadSpec{
		Kind: s.Kind, Name: s.Name, Source: s.Source, Image: apitypes.ImageSpec{PythonVersion: s.Image.PythonVersion},
		Runtime: s.Runtime, Resources: s.Resources, TimeoutSeconds: s.TimeoutSeconds, ClientContract: s.ClientContract, Http: s.Http, Authorized: s.Authorized,
	}
}

// StopWorkload stops admission to the workload. Planning drains its
// deployed releases and cancels their queued tasks; running tasks finish.
func (c *Control) StopWorkload(ctx context.Context, caller execution.Caller, workspace identity.WorkspaceID, id WorkloadID) (DeployedWorkload, error) {
	return c.changeWorkload(ctx, caller, workspace, id, func(ctx context.Context, _ pgx.Tx, q *Queries, row LockWorkloadRow) error {
		return applyWorkloadState(ctx, q, row, WorkloadStopped)
	})
}

// ReleaseOfVersion is the release that deployed version of workload, or
// ErrVersionNotFound.
func ReleaseOfVersion(ctx context.Context, db DBTX, workload uuid.UUID, version int32) (uuid.UUID, error) {
	release, err := New(db).ReleaseByVersion(ctx, ReleaseByVersionParams{WorkloadID: workload, Version: &version})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, versionNotFound(new(int(version)))
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("find version %d: %w", version, err)
	}
	return release, nil
}

// StartWorkload lets the workload admit tasks again. With a version, that
// deployed version becomes active first, which rolls back or forward.
func (c *Control) StartWorkload(ctx context.Context, caller execution.Caller, workspace identity.WorkspaceID, id WorkloadID, version *int) (DeployedWorkload, error) {
	return c.changeWorkload(ctx, caller, workspace, id, func(ctx context.Context, tx pgx.Tx, q *Queries, row LockWorkloadRow) error {
		if version != nil {
			selected, err := readRelease(ctx, q, workspace, id, version)
			if err != nil {
				return err
			}
			release := selected.Id
			if row.ActiveReleaseID == nil || *row.ActiveReleaseID != release {
				if err := execution.HoldWorkspaceImages(ctx, tx, workspace, selected.Spec); err != nil {
					return err
				}
				if err := schedules.Apply(ctx, tx, row.ID, selected.Spec.Cron); err != nil {
					return err
				}
				if err := q.SetActiveRelease(ctx, SetActiveReleaseParams{ID: row.ID, ReleaseID: release}); err != nil {
					return fmt.Errorf("activate version %d: %w", *version, err)
				}
				if err := q.EnqueueDeployedWebhook(ctx, EnqueueDeployedWebhookParams{ReleaseID: release, PreviousReleaseID: row.ActiveReleaseID}); err != nil {
					return fmt.Errorf("enqueue workload.deployed webhooks: %w", err)
				}
			}
			row.ActiveReleaseID = &release
		} else if row.ActiveReleaseID == nil {
			return apitypes.Missing(ErrNotFound, "workload %s", uuid.UUID(id))
		}
		if _, err := execution.RetryStarts(ctx, tx, []uuid.UUID{*row.ActiveReleaseID}); err != nil {
			return err
		}
		return applyWorkloadState(ctx, q, row, WorkloadActive)
	})
}

// DeleteWorkload deletes the workload and every version of it. Planning
// retires its releases: containers stop and queued and running tasks are
// cancelled. The name is free for a later deploy.
func (c *Control) DeleteWorkload(ctx context.Context, caller execution.Caller, workspace identity.WorkspaceID, id WorkloadID) (DeployedWorkload, error) {
	return c.changeWorkload(ctx, caller, workspace, id, func(ctx context.Context, tx pgx.Tx, q *Queries, row LockWorkloadRow) error {
		if err := schedules.Apply(ctx, tx, row.ID, nil); err != nil {
			return err
		}
		return applyWorkloadState(ctx, q, row, WorkloadDeleted)
	})
}

func (c *Control) changeWorkload(ctx context.Context, caller execution.Caller, workspace identity.WorkspaceID, id WorkloadID,
	change func(context.Context, pgx.Tx, *Queries, LockWorkloadRow) error,
) (DeployedWorkload, error) {
	var out DeployedWorkload
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		if err := changeWorkloadIn(ctx, tx, q, caller, workspace, id, change); err != nil {
			return err
		}
		var err error
		out, err = c.workloadView(ctx, q, workspace, id)
		return err
	})
	if err != nil {
		return DeployedWorkload{}, fmt.Errorf("change workload %s: %w", uuid.UUID(id), err)
	}
	return out, nil
}

func changeWorkloadIn(ctx context.Context, tx pgx.Tx, q *Queries, caller execution.Caller, workspace identity.WorkspaceID, id WorkloadID,
	change func(context.Context, pgx.Tx, *Queries, LockWorkloadRow) error,
) error {
	row, err := q.LockWorkload(ctx, LockWorkloadParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)})
	if errors.Is(err, pgx.ErrNoRows) {
		return apitypes.Missing(ErrNotFound, "workload %s", uuid.UUID(id))
	}
	if err != nil {
		return fmt.Errorf("lock workload: %w", err)
	}
	if WorkloadState(row.DesiredState) == WorkloadDeleted || AppState(row.AppState) == AppDeleted {
		return apitypes.Missing(ErrNotFound, "workload %s", uuid.UUID(id))
	}
	if row.System != (caller == execution.CallerDatabases) {
		if row.System {
			return reserved(row.AppName)
		}
		return apitypes.Missing(ErrNotFound, "workload %s", uuid.UUID(id))
	}
	if err := change(ctx, tx, q, row); err != nil {
		return err
	}
	if err := database.Notify(ctx, tx, database.ChannelExecution, row.ID.String()); err != nil {
		return err
	}
	return execution.PodsChanged(ctx, tx, workspace)
}

func applyWorkloadState(ctx context.Context, q *Queries, row LockWorkloadRow, state WorkloadState) error {
	if WorkloadState(row.DesiredState) == state {
		return nil
	}
	if err := q.SetWorkloadState(ctx, SetWorkloadStateParams{ID: row.ID, DesiredState: string(state)}); err != nil {
		return fmt.Errorf("set workload state: %w", err)
	}
	return nil
}

func (c *Control) workloadView(ctx context.Context, q *Queries, workspace identity.WorkspaceID, id WorkloadID) (DeployedWorkload, error) {
	row, err := q.WorkloadView(ctx, WorkloadViewParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)})
	if errors.Is(err, pgx.ErrNoRows) {
		return DeployedWorkload{}, apitypes.Missing(ErrNotFound, "workload %s", uuid.UUID(id))
	}
	if err != nil {
		return DeployedWorkload{}, fmt.Errorf("read workload: %w", err)
	}
	return workloadOut(row), nil
}

func shownState(workload WorkloadState, app AppState) apitypes.WorkloadState {
	switch {
	case app == AppDeleted:
		return apitypes.WorkloadStateDeleted
	case app == AppPaused && workload == WorkloadActive:
		return apitypes.WorkloadStatePaused
	}
	return apitypes.WorkloadState(workload)
}

func workloadOut(row WorkloadViewRow) DeployedWorkload {
	appState := apitypes.AppState(row.AppState)
	return DeployedWorkload{Spec: row.Spec, Workload: apitypes.Workload{
		Id: row.ID, App: row.AppName, Name: row.Name, Kind: apitypes.WorkloadKind(row.Kind),
		State: shownState(WorkloadState(row.DesiredState), AppState(row.AppState)), AppState: &appState,
		Version: database.IntOf(row.Version), ReleaseId: row.ReleaseID,
		RunningContainers: int(row.RunningContainers), CreatedAt: row.CreatedAt, DeployedAt: row.DeployedAt,
	}}
}

// VersionPage is one page of a workload's deployed versions, newest first.
type VersionPage struct {
	Versions []apitypes.Version
	Next     string
}

// ListVersions returns the workload's deployed versions, newest first.
func (c *Control) ListVersions(ctx context.Context, workspace identity.WorkspaceID, id WorkloadID, limit int, cursor string) (VersionPage, error) {
	if _, err := c.workloadView(ctx, c.queries, workspace, id); err != nil {
		return VersionPage{}, err
	}
	before := int32(math.MaxInt32)
	if err := apitypes.DecodeCursor(cursor, &before); err != nil {
		return VersionPage{}, err
	}
	size := database.PageSize[int](limit)
	rows, err := c.queries.ListVersions(ctx, ListVersionsParams{
		WorkloadID: uuid.UUID(id), Before: &before, MaxRows: int64(size) + 1,
	})
	if err != nil {
		return VersionPage{}, fmt.Errorf("list versions: %w", err)
	}
	var page VersionPage
	rows, more := database.Page(rows, size)
	if more {
		page.Next = apitypes.EncodeCursor(rows[len(rows)-1].Version)
	}
	page.Versions = make([]apitypes.Version, len(rows))
	for n, row := range rows {
		page.Versions[n] = apitypes.Version{
			ReleaseId: row.ID, Version: int(row.Version), Active: row.Active, CreatedAt: row.CreatedAt,
		}
	}
	return page, nil
}

// PlanDeployment previews a deploy of workloads to app: each listed workload
// is added or redeployed, with what would refuse it, and each deployed
// workload the request omits is retained, or removed with prune.
func (c *Control) PlanDeployment(ctx context.Context, workspace identity.WorkspaceID, app string, req apitypes.DeploymentRequest) (apitypes.DeploymentPlan, error) {
	functions, err := resolveFunctions(req.Workloads)
	if err != nil {
		return apitypes.DeploymentPlan{}, err
	}
	if err := refuseDatabases(functions); err != nil {
		return apitypes.DeploymentPlan{}, err
	}
	type key struct{ kind, name string }
	listed := map[key]bool{}
	for _, w := range req.Workloads {
		listed[key{string(w.Kind), w.Name}] = true
	}
	prune := req.Prune != nil && *req.Prune
	current := map[key]int{}
	var deployed []PlanWorkloadsRow
	appID, err := c.resolveApp(ctx, c.queries, workspace, app)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return apitypes.DeploymentPlan{}, err
	default:
		deployed, err = c.queries.PlanWorkloads(ctx, appID)
		if err != nil {
			return apitypes.DeploymentPlan{}, fmt.Errorf("read deployed workloads: %w", err)
		}
		for _, row := range deployed {
			current[key{row.Kind, row.Name}] = int(row.Versions)
		}
	}
	refused, _, err := refusals(ctx, c.pool, uuid.UUID(workspace), app, prune, withoutDatabaseSecrets(req.Workloads))
	if err != nil {
		return apitypes.DeploymentPlan{}, err
	}
	items := make([]apitypes.DeploymentPlanItem, 0, len(req.Workloads)+len(deployed))
	for _, w := range req.Workloads {
		versions, ok := current[key{string(w.Kind), w.Name}]
		action := apitypes.Add
		if ok {
			action = apitypes.Redeploy
		}
		item := apitypes.DeploymentPlanItem{Kind: w.Kind, Name: w.Name, Action: action, Versions: versions}
		for _, r := range refused {
			if r.Kind == w.Kind && r.Name == w.Name {
				item.Refusals = new(append(pick.Value(item.Refusals), r))
			}
		}
		items = append(items, item)
	}
	sort.Slice(items, func(a, b int) bool {
		if items[a].Kind != items[b].Kind {
			return items[a].Kind < items[b].Kind
		}
		return items[a].Name < items[b].Name
	})
	for _, row := range deployed {
		if listed[key{row.Kind, row.Name}] {
			continue
		}
		action := apitypes.Retain
		if prune {
			action = apitypes.Remove
		}
		items = append(items, apitypes.DeploymentPlanItem{
			Kind: apitypes.WorkloadKind(row.Kind), Name: row.Name, Action: action, Versions: int(row.Versions),
		})
	}
	return apitypes.DeploymentPlan{App: app, Prune: prune, Items: items}, nil
}
