// Package control owns apps, their workloads and immutable releases, and
// which release each workload runs. It asks execution for work through the
// database; it never changes tasks or containers.
package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// ErrNotFound means the app or function does not exist.
var ErrNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "not found"}

var ErrNothingToDeploy error = apitypes.Invalid("a deploy needs at least one workload unless it prunes")

func labelled(spec apitypes.WorkloadSpec) string {
	kind := string(spec.Kind)
	switch {
	case spec.Kind == apitypes.WorkloadKindWeb:
		kind = "web app"
	case spec.Pod != nil:
		kind = string(spec.Pod.Kind)
	}
	return kind + " " + spec.Name
}

func invalidSpec(spec apitypes.WorkloadSpec, reason string) error {
	return apitypes.Invalid("%s: %s", labelled(spec), reason)
}

type Control struct {
	pool    *pgxpool.Pool
	queries *Queries
}

func NewControl(pool *pgxpool.Pool) *Control {
	return &Control{pool: pool, queries: New(pool)}
}

// Resolve fills every default of spec, so a release records the complete
// configuration it runs with and equal configurations have equal digests.
func Resolve(spec apitypes.WorkloadSpec) (apitypes.WorkloadSpec, error) {
	out := spec
	if err := checkKind(spec); err != nil {
		return out, err
	}
	if database := spec.Pod != nil && spec.Pod.Database != nil; !database && spec.Image.PythonVersion == nil && spec.Image.ImageId == nil {
		return out, invalidSpec(spec, "the image has no ID and names no python_version")
	}
	out.TimeoutSeconds = new(pick.Or(spec.TimeoutSeconds, 3600))
	out.Concurrency = new(pick.Or(spec.Concurrency, 1))
	out.MaxPendingTasks = new(pick.Or(spec.MaxPendingTasks, 100))

	if r := spec.Resources; r.CpuLimitMillis != nil && *r.CpuLimitMillis < r.CpuMillis {
		return out, invalidSpec(spec, "the cpu limit is below the cpu the workload requests")
	}
	if r := spec.Resources; r.MemoryLimitMib != nil && *r.MemoryLimitMib < r.MemoryMib {
		return out, invalidSpec(spec, "the memory limit is below the memory the workload requests")
	}

	scaler := apitypes.Autoscaler{}
	if spec.Autoscaler != nil {
		scaler = *spec.Autoscaler
	}
	scaler.MinContainers = new(pick.Or(scaler.MinContainers, 0))
	scaler.MaxContainers = new(pick.Or(scaler.MaxContainers, 1))
	scaler.TasksPerContainer = new(pick.Or(scaler.TasksPerContainer, 1))
	if *scaler.MinContainers > *scaler.MaxContainers {
		return out, invalidSpec(spec, "min_containers is above max_containers")
	}
	out.Autoscaler = &scaler

	retry := apitypes.RetryPolicy{MaxAttempts: 1}
	if spec.RetryPolicy != nil {
		retry = *spec.RetryPolicy
	}
	retry.DelaySeconds = new(pick.Or(retry.DelaySeconds, 0))
	retry.Backoff = new(pick.Or(retry.Backoff, apitypes.Fixed))
	out.RetryPolicy = &retry

	env := map[string]string{}
	if spec.Environment != nil {
		for k, v := range *spec.Environment {
			env[k] = v
		}
	}
	out.Environment = &env
	if spec.Volumes != nil {
		if err := storage.ValidateVolumes(*spec.Volumes); err != nil {
			return out, invalidSpec(spec, err.Error())
		}
	}
	if err := resolveLifecycle(spec, &out); err != nil {
		return out, err
	}
	if err := resolveHTTP(spec, &out); err != nil {
		return out, err
	}
	return out, resolvePod(spec, &out)
}

type resolvedFunction struct {
	spec   apitypes.WorkloadSpec
	digest []byte
	source storage.Digest
}

// resolveFunction resolves spec and takes the SHA-256 of its JSON as the
// digest. encoding/json writes struct fields in declaration order and map
// keys sorted, so the encoding is canonical for a given spec.
func resolveFunction(spec apitypes.WorkloadSpec) (resolvedFunction, error) {
	resolved, err := Resolve(spec)
	if err != nil {
		return resolvedFunction{}, err
	}
	encoded, err := json.Marshal(resolved)
	if err != nil {
		return resolvedFunction{}, fmt.Errorf("encode spec: %w", err)
	}
	digest := sha256.Sum256(encoded)
	source, err := storage.ParseDigest(spec.Source.Sha256)
	if err != nil {
		return resolvedFunction{}, invalidSpec(spec, "the source digest is not lowercase hex SHA-256")
	}
	return resolvedFunction{spec: resolved, digest: digest[:], source: source}, nil
}

func resolveFunctions(specs []apitypes.WorkloadSpec) ([]resolvedFunction, error) {
	out := make([]resolvedFunction, len(specs))
	seen := map[string]bool{}
	for n, spec := range specs {
		key := workloadKey(spec)
		if seen[key] {
			return nil, invalidSpec(spec, "listed more than once")
		}
		seen[key] = true
		f, err := resolveFunction(spec)
		if err != nil {
			return nil, err
		}
		out[n] = f
	}
	return out, nil
}

func addRelease(ctx context.Context, q *Queries, workload uuid.UUID, f resolvedFunction, version *int32) (InsertReleaseRow, error) {
	row, err := q.InsertRelease(ctx, InsertReleaseParams{
		WorkloadID: workload, Version: version,
		Spec: f.spec, SpecDigest: f.digest, SourceSha256: f.source[:], Traceparent: telemetry.StoredTraceParent(ctx),
	})
	if err != nil {
		return row, fmt.Errorf("insert release of %s: %w", f.spec.Name, err)
	}
	return row, nil
}

// admit refuses functions a deploy may not hold, then returns their app,
// created when missing, once every source is registered.
func admit(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, app string, prune bool, functions []resolvedFunction) (UpsertAppRow, error) {
	if err := refuseDatabases(functions); err != nil {
		return UpsertAppRow{}, err
	}
	appRow, err := ensureApp(ctx, tx, q, workspace, app, false, prune, functions)
	if errors.Is(err, errAppOfOtherKind) {
		return UpsertAppRow{}, reserved(app)
	}
	if err != nil {
		return UpsertAppRow{}, err
	}
	return appRow, requireSources(ctx, q, workspace, functions)
}

func refuseDatabases(functions []resolvedFunction) error {
	for _, f := range functions {
		if f.spec.Pod != nil && f.spec.Pod.Kind == apitypes.PodKindDatabase {
			return invalidSpec(f.spec, "a database is created as a database, not deployed")
		}
	}
	return nil
}

func ensureApp(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, app string, system, prune bool, functions []resolvedFunction) (UpsertAppRow, error) {
	specs := make([]apitypes.WorkloadSpec, len(functions))
	for n, f := range functions {
		specs[n] = f.spec
	}
	if err := checkDeploy(ctx, tx, uuid.UUID(workspace), app, prune, specs); err != nil {
		return UpsertAppRow{}, err
	}
	if err := execution.HoldWorkspaceImages(ctx, tx, workspace, specs...); err != nil {
		return UpsertAppRow{}, err
	}
	appRow, err := q.UpsertApp(ctx, UpsertAppParams{WorkspaceID: uuid.UUID(workspace), Name: app, System: system})
	if errors.Is(err, pgx.ErrNoRows) {
		return UpsertAppRow{}, errAppOfOtherKind
	}
	if err != nil {
		return UpsertAppRow{}, fmt.Errorf("upsert app: %w", err)
	}
	return appRow, nil
}

func requireSources(ctx context.Context, q *Queries, workspace identity.WorkspaceID, functions []resolvedFunction) error {
	digests := make([][]byte, len(functions))
	for n, f := range functions {
		digests[n] = f.source[:]
	}
	registered, err := q.RegisteredSources(ctx, RegisteredSourcesParams{WorkspaceID: uuid.UUID(workspace), Digests: digests})
	if err != nil {
		return fmt.Errorf("read registered sources: %w", err)
	}
	have := map[string]bool{}
	for _, d := range registered {
		have[string(d)] = true
	}
	for _, f := range functions {
		if !have[string(f.source[:])] {
			return invalidSpec(f.spec, "source "+f.source.String()+" is not uploaded")
		}
	}
	return nil
}

// Deploy makes the app's functions match req in one transaction. Each
// function whose resolved spec differs from its active release gets the next
// version, which becomes active in the same commit; an identical spec keeps
// the active release. With prune, unlisted deployed functions are deleted.
func (c *Control) Deploy(ctx context.Context, workspace identity.WorkspaceID, app string, req apitypes.DeploymentRequest) (apitypes.Deployment, error) {
	if len(req.Workloads) == 0 && (req.Prune == nil || !*req.Prune) {
		return apitypes.Deployment{}, ErrNothingToDeploy
	}
	ctx, span := telemetry.Start(ctx, "control.deploy", trace.WithAttributes(attribute.Int("lazycloud.workloads", len(req.Workloads))))
	defer span.End()
	functions, err := resolveFunctions(req.Workloads)
	if err != nil {
		return apitypes.Deployment{}, err
	}

	var out apitypes.Deployment
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		appRow, err := admit(ctx, tx, q, workspace, app, req.Prune != nil && *req.Prune, functions)
		if err != nil {
			return err
		}

		releases := make([]apitypes.Release, len(functions))
		for _, n := range lockOrder(functions) {
			release, _, err := deployFunction(ctx, tx, q, uuid.UUID(workspace), appRow, functions[n], true)
			if err != nil {
				return err
			}
			releases[n] = release
		}

		pruned := []string{}
		removed := 0
		if req.Prune != nil && *req.Prune {
			keep := make([]string, len(functions))
			for n, f := range functions {
				keep[n] = workloadKey(f.spec)
			}
			rows, err := q.PruneFunctions(ctx, PruneFunctionsParams{AppID: appRow.ID, Keep: keep})
			if err != nil {
				return fmt.Errorf("prune functions: %w", err)
			}
			for _, row := range rows {
				pruned = append(pruned, row.Name)
				removed += int(row.Versions)
			}
			sort.Strings(pruned)
			if len(rows) > 0 {
				if err := schedules.EndRetired(ctx, tx, appRow.ID); err != nil {
					return err
				}
				if err := database.Notify(ctx, tx, database.ChannelExecution, appRow.ID.String()); err != nil {
					return err
				}
			}
		}
		if len(pruned) > 0 || slices.ContainsFunc(functions, func(f resolvedFunction) bool { return f.spec.Kind == apitypes.WorkloadKindPod }) {
			if err := execution.PodsChanged(ctx, tx, workspace); err != nil {
				return err
			}
		}
		view, err := c.appView(ctx, q, workspace, appRow.ID)
		if err != nil {
			return err
		}
		out = apitypes.Deployment{
			App:             view,
			Releases:        releases,
			Pruned:          pruned,
			RemovedVersions: removed,
		}
		return nil
	})
	if err != nil {
		return apitypes.Deployment{}, fmt.Errorf("deploy %s: %w", app, err)
	}
	return out, nil
}

func workloadKey(spec apitypes.WorkloadSpec) string {
	return string(spec.Kind) + ":" + spec.Name
}

func lockOrder(functions []resolvedFunction) []int {
	order := make([]int, len(functions))
	for n := range order {
		order[n] = n
	}
	sort.Slice(order, func(a, b int) bool { return functions[order[a]].spec.Name < functions[order[b]].spec.Name })
	return order
}

func deployFunction(ctx context.Context, tx pgx.Tx, q *Queries, workspace uuid.UUID, app UpsertAppRow, f resolvedFunction, announce bool) (apitypes.Release, uuid.UUID, error) {
	workload, err := q.UpsertWorkload(ctx, UpsertWorkloadParams{
		AppID: app.ID, Kind: string(f.spec.Kind), Name: f.spec.Name, State: string(WorkloadActive), Activate: true,
	})
	if err != nil {
		return apitypes.Release{}, uuid.Nil, fmt.Errorf("upsert workload %s: %w", f.spec.Name, err)
	}
	if err := claimWorkloadRoute(ctx, tx, q, workspace, workload.ID, app.Name, f.spec); err != nil {
		return apitypes.Release{}, uuid.Nil, err
	}
	if err := schedules.Apply(ctx, tx, workload.ID, f.spec.Cron); err != nil {
		return apitypes.Release{}, uuid.Nil, fmt.Errorf("schedule %s: %w", f.spec.Name, err)
	}
	if workload.ActiveReleaseID != nil {
		active, err := q.ActiveRelease(ctx, *workload.ActiveReleaseID)
		if err != nil {
			return apitypes.Release{}, uuid.Nil, fmt.Errorf("read active release of %s: %w", f.spec.Name, err)
		}
		if err := database.Notify(ctx, tx, database.ChannelExecution, active.ID.String()); err != nil {
			return apitypes.Release{}, uuid.Nil, err
		}
		if bytes.Equal(active.SpecDigest, f.digest) {
			if err := replaceOldSecrets(ctx, tx, workspace, active.ID, f.spec); err != nil {
				return apitypes.Release{}, uuid.Nil, err
			}
			if _, err := execution.RetryStarts(ctx, tx, []uuid.UUID{active.ID}); err != nil {
				return apitypes.Release{}, uuid.Nil, err
			}
			return apitypes.Release{
				Id: active.ID, Name: f.spec.Name, Version: database.IntOf(active.Version), CreatedAt: active.CreatedAt, Spec: f.spec,
			}, workload.ID, nil
		}
	}
	inserted, err := addRelease(ctx, q, workload.ID, f, &workload.NextVersion)
	if err != nil {
		return apitypes.Release{}, uuid.Nil, err
	}
	if err := q.ActivateRelease(ctx, ActivateReleaseParams{ReleaseID: inserted.ID, ID: workload.ID}); err != nil {
		return apitypes.Release{}, uuid.Nil, fmt.Errorf("activate release of %s: %w", f.spec.Name, err)
	}
	if announce {
		if err := q.EnqueueDeployedWebhook(ctx, EnqueueDeployedWebhookParams{ReleaseID: inserted.ID, PreviousReleaseID: workload.ActiveReleaseID}); err != nil {
			return apitypes.Release{}, uuid.Nil, fmt.Errorf("enqueue workload.deployed webhooks of %s: %w", f.spec.Name, err)
		}
	}
	if err := database.Notify(ctx, tx, database.ChannelExecution, inserted.ID.String()); err != nil {
		return apitypes.Release{}, uuid.Nil, err
	}
	return apitypes.Release{
		Id: inserted.ID, Name: f.spec.Name, Version: database.IntOf(inserted.Version), CreatedAt: inserted.CreatedAt, Spec: f.spec,
	}, workload.ID, nil
}

func replaceOldSecrets(ctx context.Context, tx pgx.Tx, workspace, release uuid.UUID, spec apitypes.WorkloadSpec) error {
	changed, err := secrets.UserSecretsChangedAt(ctx, tx, workspace, secrets.Used(spec))
	if err != nil || changed == nil {
		return err
	}
	return execution.ReplaceServingContainers(ctx, tx, []uuid.UUID{release}, changed)
}
