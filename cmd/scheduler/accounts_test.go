package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

func TestWorkspaceDeletion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, ident, exec, store, loops, admin := newDeletion(t)
	logger := loops.logger
	keep, doomed := workspace(t, ident, "keep"), workspace(t, ident, "doomed")
	keepSource := uploadSource(t, store, keep.ID)
	uploadSource(t, store, doomed.ID)
	keepRelease := deployFunction(t, pool, keep.ID)
	release := deployFunction(t, pool, doomed.ID)

	tasks, err := exec.Submit(ctx, execution.SubmitRequest{
		Workspace: doomed.ID, App: "reports", Function: "summarize",
		Inputs: []execution.TaskInput{{Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(`{"args":[],"kwargs":{}}`)}}, {Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(`{"args":[],"kwargs":{}}`)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	host, container := readyContainer(t, pool, doomed.ID, release)
	listener := database.NewListener(pool, logger, database.ChannelClaim)
	claimed, err := exec.ClaimTasks(ctx, listener, host, container, 1, 0)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim %v %v", claimed, err)
	}
	var finishedBuild, runningBuild, buildContainer uuid.UUID
	err = pool.QueryRow(ctx, `
with img as (insert into images (digest, id, dockerfile, python_version, architecture)
             values (sha256('a'), 'img_aaaaaaaaaaaaaaaaaaaaaaaa', 'FROM a', '3.12', 'amd64'),
                    (sha256('b'), 'img_bbbbbbbbbbbbbbbbbbbbbbbb', 'FROM b', '3.12', 'amd64') returning digest),
     grants as (insert into workspace_images (workspace_id, image_digest)
                select ws, digest from img, unnest(array[$1::uuid, $2::uuid]) ws returning 1),
     done as (insert into image_builds (image_digest, state, workspace_id, deadline_at, finished_at)
              values (sha256('a'), 'succeeded', $1, now() + interval '1 hour', now()) returning id),
     live as (insert into image_builds (image_digest, state, workspace_id, deadline_at)
              values (sha256('b'), 'building', $1, now() + interval '1 hour') returning id),
     c as (insert into containers (workspace_id, image_build_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
           select $1, live.id, 'ready', $3, 1, 1000, 1 << 28, now(), now() from live returning id)
select done.id, live.id, c.id from done, live, c`, uuid.UUID(doomed.ID), uuid.UUID(keep.ID), uuid.UUID(host)).Scan(&finishedBuild, &runningBuild, &buildContainer)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ident.DeleteWorkspace(ctx, admin, "doomed"); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Plan(ctx, logger); err != nil {
		t.Fatal(err)
	}
	loops.deleteWorkspaces(ctx)
	for _, task := range tasks {
		got, err := exec.GetTask(ctx, listener, doomed.ID, task.ID, 0)
		if err != nil || got.Status != execution.TaskCancelled {
			t.Fatalf("task %s: %+v %v", task.ID, got.Status, err)
		}
	}
	if _, err := ident.GetWorkspace(ctx, admin, "doomed"); err != nil {
		t.Fatalf("finished before the containers stopped: %v", err)
	}
	var state, buildState, buildContainerState string
	if err := pool.QueryRow(ctx, `select (select state from containers where id = $1), (select state from containers where id = $2),
		(select state from image_builds where id = $3)`, uuid.UUID(container), buildContainer, runningBuild).
		Scan(&state, &buildContainerState, &buildState); err != nil || state != "draining" || buildContainerState != "draining" || buildState != "failed" {
		t.Fatalf("container %s, build container %s, running build %s, %v", state, buildContainerState, buildState, err)
	}
	for _, exited := range []execution.ContainerID{container, execution.ContainerID(buildContainer)} {
		if _, err := exec.ApplyReport(ctx, host, execution.ContainerReport{
			Container: exited, Phase: execution.ReportExited, ObservedAt: time.Now(),
			Exit: &execution.ContainerExit{Reason: execution.StopRequested},
		}); err != nil {
			t.Fatal(err)
		}
	}

	loops.deleteWorkspaces(ctx)
	if _, err := ident.GetWorkspace(ctx, admin, "doomed"); err != nil {
		t.Fatalf("finished before the containers' last usage was billed: %v", err)
	}
	dbtest.Exec(t, pool, "update container_metric_rollup set rolled_through = now() + interval '1 day'")
	if _, err := loops.billing.Meter(ctx); err != nil {
		t.Fatal(err)
	}
	loops.deleteWorkspaces(ctx)
	if _, err := ident.GetWorkspace(ctx, admin, "doomed"); err == nil {
		t.Fatal("workspace remains")
	}
	var queued, kept int
	if err := pool.QueryRow(ctx, `select count(*) filter (where reference like '%' || $1), count(*) filter (where reference like '%' || $2)
		from image_reference_deletions`, doomed.ID.String(), keep.ID.String()).Scan(&queued, &kept); err != nil || queued != 2 || kept != 0 {
		t.Fatalf("repositories queued for the sweep: %d of the deleted workspace (want its build cache and filesystems), %d of the kept one, %v", queued, kept, err)
	}
	var billed int
	if err := pool.QueryRow(ctx, "select count(distinct source_id) from ledger_entries where source_id = any($1)",
		[]uuid.UUID{uuid.UUID(container), buildContainer}).Scan(&billed); err != nil || billed != 2 {
		t.Fatalf("containers billed before their rows went: %d %v", billed, err)
	}
	if progress, err := store.DeleteWorkspaceStorage(ctx, slog.New(slog.DiscardHandler), doomed.ID); err != nil || progress != storage.DeletionDone {
		t.Fatalf("objects left: %s err %v", progress, err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `select (select count(*) from tasks where workspace_id = $1) + (select count(*) from containers where workspace_id = $1)
		+ (select count(*) from source_objects where workspace_id = $1)`, uuid.UUID(doomed.ID)).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows left %d %v", rows, err)
	}
	if _, err := exec.Plan(ctx, logger); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := pool.QueryRow(ctx, "select count(*) from containers where release_id = $1 and state = 'pending'", keepRelease).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("kept workspace containers %d %v", pending, err)
	}
	if upload, err := store.RegisterSource(ctx, keep.ID, keepSource.digest, keepSource.size); err != nil || !upload.Present {
		t.Fatalf("kept source %+v %v", upload, err)
	}
	var owner uuid.UUID
	for _, build := range []uuid.UUID{finishedBuild, runningBuild} {
		if err := pool.QueryRow(ctx, "select workspace_id from image_builds where id = $1", build).Scan(&owner); err != nil || owner != uuid.UUID(keep.ID) {
			t.Fatalf("shared build %s owner %s %v", build, owner, err)
		}
	}
}

func newDeletion(t *testing.T) (*pgxpool.Pool, *identity.Identity, *execution.Execution, *storage.Storage, *accountLoops, identity.Principal) {
	t.Helper()
	ctx := t.Context()
	pool := dbtest.New(t)
	logger := slog.New(slog.DiscardHandler)
	ident := identity.NewIdentity(pool, identity.Config{})
	exec := execution.NewExecution(pool)
	comp := compute.NewCompute(pool, nil, compute.Config{SessionPool: pool})
	store := storage.NewStorage(pool, storagetest.Config(t), comp)
	bill := billing.NewBilling(pool, billing.Config{SessionPool: pool}, logger)
	loops := &accountLoops{
		identity: ident, notifications: notifications.NewNotifications(pool, nil, logger),
		execution: exec, images: testImages(t, pool, exec, store), storage: store, billing: bill, logger: logger,
		databases: databases.NewDatabases(pool, store, comp, exec, secretstest.New(t, pool), databases.DefaultConfig()),
	}
	adminUser, err := ident.CreateUser(ctx, "admin@example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bill.SetComplimentary(ctx, uuid.UUID(adminUser), true); err != nil {
		t.Fatal(err)
	}
	token, err := ident.CreateToken(ctx, "admin@example.com", "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := ident.Authenticate(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	return pool, ident, exec, store, loops, admin
}

func workspace(t *testing.T, ident *identity.Identity, name string) identity.Workspace {
	t.Helper()
	ws, err := ident.CreateWorkspace(t.Context(), name, "admin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

type source struct {
	digest storage.Digest
	size   int64
}

func uploadSource(t *testing.T, store *storage.Storage, ws identity.WorkspaceID) source {
	t.Helper()
	archive := make([]byte, 256)
	_, _ = rand.Read(archive)
	digest := storage.Digest(sha256.Sum256(archive))
	upload, err := store.RegisterSource(t.Context(), ws, digest, int64(len(archive)))
	if err != nil || upload.Upload == nil {
		t.Fatalf("register %+v %v", upload, err)
	}
	req, err := http.NewRequestWithContext(t.Context(), upload.Upload.Method, upload.Upload.URL, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range upload.Upload.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put source: %d", resp.StatusCode)
	}
	if upload, err := store.RegisterSource(t.Context(), ws, digest, int64(len(archive))); err != nil || !upload.Present {
		t.Fatalf("record source %+v %v", upload, err)
	}
	return source{digest: digest, size: int64(len(archive))}
}

func deployFunction(t *testing.T, pool *pgxpool.Pool, ws identity.WorkspaceID) uuid.UUID {
	t.Helper()
	spec := `{"name":"summarize","runtime": "python", "handler": "m:f","source":{"sha256":"00"},"image":{"python_version":"3.12"},
		"resources":{"cpu_millis":1000,"memory_mib":256},"autoscaler":{"min_containers":1,"max_containers":2},
		"timeout_seconds":3600,"concurrency":1,"keep_warm_seconds":10,"max_pending_tasks":100,"retry_policy":{"max_attempts":1}}`
	var release uuid.UUID
	err := pool.QueryRow(t.Context(), `
with app as (insert into apps (workspace_id, name, state) values ($1, 'reports', 'active') returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'summarize', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, $2::jsonb, sha256('spec'), sha256('src') from wl returning id)
select id from rel`, uuid.UUID(ws), spec).Scan(&release)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `update workloads w set active_release_id = r.id, next_version = 2
		from releases r where r.workload_id = w.id and r.id = $1`, release); err != nil {
		t.Fatal(err)
	}
	return release
}

func readyContainer(t *testing.T, pool *pgxpool.Pool, ws identity.WorkspaceID, release uuid.UUID) (compute.HostID, execution.ContainerID) {
	t.Helper()
	var host, container uuid.UUID
	err := pool.QueryRow(t.Context(), `
with host as (insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, last_seen_at)
              values ('h', sha256(gen_random_uuid()::text::bytea), 'online', 4000, 1 << 32, now()) returning id),
     ctr as (insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
             select $1, $2, (select workload_id from releases where id = $2), 'ready', host.id, 1, 1000, 1 << 28, now(), now() from host returning id)
select host.id, ctr.id from host, ctr`, uuid.UUID(ws), release).Scan(&host, &container)
	if err != nil {
		t.Fatal(err)
	}
	return compute.HostID(host), execution.ContainerID(container)
}

func testImages(t *testing.T, pool *pgxpool.Pool, exec *execution.Execution, store *storage.Storage) *images.Images {
	t.Helper()
	im, err := images.NewImages(pool, exec, secretstest.New(t, pool), store, images.Config{PlatformTransferBackoff: images.PlatformTransferBackoff})
	if err != nil {
		t.Fatal(err)
	}
	return im
}
