package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type workload struct {
	id            uuid.UUID
	workspace     identity.WorkspaceID
	workspaceName string
	appID         uuid.UUID
	app, name     string
	kind          apitypes.WorkloadKind
	// refusal is what a request is told while the workload takes none.
	refusal   error
	subdomain string
	hostname  string
	active    *release
}

type release struct {
	id          uuid.UUID
	workload    uuid.UUID
	preview     bool
	workingTree bool
	version     *int
	spec        apitypes.WorkloadSpec
	capacity    int
	authorized  bool
	timeout     time.Duration
	keepWarm    time.Duration
	maxPending  int
	route       string
	methods     []string
	attempts    int
}

func newRelease(id, workload uuid.UUID, version *int32, rawSpec []byte) (*release, error) {
	var spec apitypes.WorkloadSpec
	if err := json.Unmarshal(rawSpec, &spec); err != nil {
		return nil, fmt.Errorf("decode release spec: %w", err)
	}
	r := &release{
		id: id, workload: workload, preview: version != nil && *version < 0, workingTree: version == nil, spec: spec,
		version:  database.IntOf(version),
		capacity: 1, authorized: true, timeout: time.Hour, maxPending: 100, attempts: 1,
	}
	concurrency := 1
	if spec.Concurrency != nil {
		concurrency = *spec.Concurrency
	}
	if spec.TimeoutSeconds != nil {
		r.timeout = time.Duration(*spec.TimeoutSeconds) * time.Second
	}
	if spec.KeepWarmSeconds != nil {
		r.keepWarm = time.Duration(*spec.KeepWarmSeconds) * time.Second
	}
	if spec.MaxPendingTasks != nil {
		r.maxPending = *spec.MaxPendingTasks
	}
	if spec.Authorized != nil {
		r.authorized = *spec.Authorized
	}
	if spec.RetryPolicy != nil {
		r.attempts = max(1, spec.RetryPolicy.MaxAttempts)
	}
	if h := spec.Http; h != nil {
		workers := 1
		if h.Workers != nil {
			workers = *h.Workers
		}
		r.capacity = max(1, workers*concurrency)
		if h.Route != nil {
			r.route = *h.Route
		}
		if h.Methods != nil {
			for _, m := range *h.Methods {
				r.methods = append(r.methods, string(m))
			}
		}
	}
	return r, nil
}

func (r *release) allows(method string) bool {
	return slices.Contains(r.methods, method)
}

type routeTable struct {
	bySubdomain map[string]*workload
	byHostname  map[string]*workload
	byID        map[uuid.UUID]*workload
}

func (e *Edge) loadRoutes(ctx context.Context) (*routeTable, error) {
	rows, err := e.queries.Routes(ctx)
	if err != nil {
		return nil, fmt.Errorf("load routes: %w", err)
	}
	t := &routeTable{
		bySubdomain: make(map[string]*workload, len(rows)),
		byHostname:  map[string]*workload{},
		byID:        make(map[uuid.UUID]*workload, len(rows)),
	}
	for _, row := range rows {
		w := &workload{
			id: row.WorkloadID, workspace: identity.WorkspaceID(row.WorkspaceID), workspaceName: row.WorkspaceName,
			appID: row.AppID, app: row.AppName, name: row.Name, kind: apitypes.WorkloadKind(row.Kind),
			refusal:   execution.Refusal(row.AppName, row.AppState, row.DesiredState, errStopped),
			subdomain: row.Subdomain,
		}
		if row.Hostname != nil && row.HostnameReady {
			w.hostname = *row.Hostname
			t.byHostname[w.hostname] = w
		}
		if row.ReleaseID != nil {
			w.active, err = newRelease(*row.ReleaseID, w.id, row.Version, row.Spec)
			if err != nil {
				return nil, err
			}
		}
		t.bySubdomain[w.subdomain] = w
		t.byID[w.id] = w
	}
	return t, nil
}

var errNoRoute = errors.New("no workload answers on this host")

type target struct {
	workload   *workload
	release    *release
	latest     bool
	container  *uuid.UUID
	authorized bool
}

func (t target) withPolicy(activeAuthorized bool) target {
	t.authorized = t.release.authorized || activeAuthorized
	return t
}

func (w *workload) activeAuthorized() bool { return w.active != nil && w.active.authorized }

func (e *Edge) resolve(ctx context.Context, host string) (target, error) {
	label, under := e.urls.hostLabel(host)
	return e.resolveLabel(ctx, label, under)
}

func (e *Edge) resolveLabel(ctx context.Context, label string, under bool) (target, error) {
	arrived := time.Now()
	if under {
		if id, err := uuid.Parse(label); err == nil {
			return e.resolveID(ctx, id)
		}
	}
	subdomain, version := deploymentLabel(label)
	lookup := func(routes *routeTable) *workload {
		if !under {
			return routes.byHostname[label]
		}
		return routes.bySubdomain[subdomain]
	}
	w := lookup(e.routes.Load())
	if w == nil || w.active == nil {
		if err := e.reloadOnMiss(ctx, arrived); err != nil {
			return target{}, err
		}
		w = lookup(e.routes.Load())
	}
	if w == nil {
		return target{}, errNoRoute
	}
	if !under || version == 0 {
		if w.active == nil {
			return target{}, errNoRoute
		}
		return target{workload: w, release: w.active, latest: true}.withPolicy(w.activeAuthorized()), nil
	}
	key := versionKey{workload: w.id, version: version}
	e.mu.Lock()
	id, known := e.versions[key]
	e.mu.Unlock()
	if !known {
		var err error
		id, err = control.ReleaseOfVersion(ctx, e.pool, w.id, version)
		if errors.Is(err, control.ErrVersionNotFound) {
			return target{}, errNoRoute
		}
		if err != nil {
			return target{}, err
		}
		e.mu.Lock()
		putCapped(e.versions, key, id, maxCachedReleases)
		e.mu.Unlock()
	}
	r, err := e.release(ctx, id)
	if err != nil {
		return target{}, err
	}
	return target{workload: w, release: r}.withPolicy(w.activeAuthorized()), nil
}

const randomIDMissTTL = 2 * time.Second

func (e *Edge) resolveID(ctx context.Context, id uuid.UUID) (target, error) {
	now := time.Now()
	e.mu.Lock()
	missed, known := e.misses[id]
	e.mu.Unlock()
	if known && now.Sub(missed) < randomIDMissTTL {
		return target{}, errNoRoute
	}
	t, err := e.readID(ctx, id)
	if errors.Is(err, errNoRoute) {
		e.mu.Lock()
		putCapped(e.misses, id, now, maxCachedReleases)
		e.mu.Unlock()
	}
	return t, err
}

func (e *Edge) readID(ctx context.Context, id uuid.UUID) (target, error) {
	row, err := e.queries.ReleaseRoute(ctx, id)
	var container *uuid.UUID
	if errors.Is(err, pgx.ErrNoRows) {
		release, cerr := e.queries.ContainerRelease(ctx, id)
		if errors.Is(cerr, pgx.ErrNoRows) {
			return target{}, errNoRoute
		}
		if cerr != nil {
			return target{}, fmt.Errorf("read container: %w", cerr)
		}
		container = &id
		row, err = e.queries.ReleaseRoute(ctx, release)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return target{}, errNoRoute
	}
	if err != nil {
		return target{}, fmt.Errorf("read release: %w", err)
	}
	r, err := e.release(ctx, row.ReleaseID)
	if err != nil {
		return target{}, err
	}
	w := &workload{
		id: row.WorkloadID, workspace: identity.WorkspaceID(row.WorkspaceID), workspaceName: row.WorkspaceName,
		appID: row.AppID, app: row.AppName, name: row.Name, kind: apitypes.WorkloadKind(row.Kind),
		refusal: refusalByID(r, row),
	}
	return target{workload: w, release: r, container: container}.withPolicy(row.ActiveAuthorized), nil
}

var errStopped = errors.New("the deployment is stopped")

// refusalByID is why a release reached by its own host takes no requests,
// or nil: a preview takes them while its lease is live, caller code until
// it is deleted, and a deployed version while its workload and app do.
func refusalByID(r *release, row ReleaseRouteRow) error {
	switch {
	case r.preview && row.PreviewLive, r.workingTree && row.AppState != "deleted" && row.DesiredState != "deleted":
		return nil
	case r.preview, r.workingTree:
		return errStopped
	}
	return execution.Refusal(row.AppName, row.AppState, row.DesiredState, errStopped)
}

func (e *Edge) release(ctx context.Context, id uuid.UUID) (*release, error) {
	e.mu.Lock()
	r := e.releases[id]
	e.mu.Unlock()
	if r != nil {
		return r, nil
	}
	row, err := e.queries.ReleaseRoute(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoRoute
	}
	if err != nil {
		return nil, fmt.Errorf("read release: %w", err)
	}
	r, err = newRelease(row.ReleaseID, row.WorkloadID, row.Version, row.Spec)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	putCapped(e.releases, id, r, maxCachedReleases)
	e.mu.Unlock()
	return r, nil
}

const maxCachedReleases = 10_000

func putCapped[K comparable, V any](m map[K]V, key K, value V, limit int) {
	if len(m) >= limit {
		clear(m)
	}
	m[key] = value
}
