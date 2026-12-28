package images_test

import (
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func (f fixture) removeWorkspace(t *testing.T, ws identity.WorkspaceID, recent ...string) {
	t.Helper()
	dbtest.Exec(t, f.pool, "delete from workspaces where id = $1", uuid.UUID(ws))
	dbtest.Exec(t, f.pool, "update image_reference_uses set used_at = now() - interval '1 year' where reference <> all($1)", append([]string{}, recent...))
}

func (f fixture) unheld(t *testing.T) []string {
	t.Helper()
	return dbtest.One[[]string](t, f.pool, "select coalesce(array_agg(id order by id), '{}') from images where unheld_since is not null")
}

func (f fixture) passGrace(t *testing.T) {
	t.Helper()
	dbtest.Exec(t, f.pool, "update images set unheld_since = now() - interval '1 year' where unheld_since is not null")
}

func (f fixture) sweepWhileCommitting(t *testing.T, tx pgx.Tx) {
	t.Helper()
	ctx := t.Context()
	swept := make(chan error, 1)
	go func() { swept <- f.images.SweepLayers(ctx, slog.New(slog.DiscardHandler)) }()
	dbtest.WaitForLockWaits(t, f.pool, 1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-swept; err != nil {
		t.Fatal(err)
	}
}

func TestOnlySharedCopiesNobodyHoldsAreCollected(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	gone, live := f.workspace(t, "gone"), f.workspace(t, "live")
	host := compute.HostID(dbtest.NewHost(t, f.pool, 64000, 1<<40))
	holds := []string{"held", "deployed", "referenced", "running", "previewed", "queued", "restorable", "building", "started"}
	ids, references := map[string]string{}, map[string]string{}
	for _, name := range append(holds, "orphan") {
		r, err := f.images.Resolve(ctx, gone, withEnv(name))
		if err != nil {
			t.Fatal(err)
		}
		repository := f.imageRepository(t, r.Image.ID)
		ids[name], references[name] = r.Image.ID, repository+"@"+pushRandom(t, repository+":built")
		dbtest.Exec(t, f.pool, "update images set reference = $2, ready_at = now() where id = $1", ids[name], references[name])
	}
	if _, err := f.images.Resolve(ctx, live, withEnv("held")); err != nil {
		t.Fatal(err)
	}
	f.deploy(t, live, "deployed", "function", "f", ids["deployed"], references["deployed"])
	_, release := f.deploy(t, live, "referenced", "function", "f", ids["referenced"], references["referenced"])
	dbtest.Exec(t, f.pool, "update releases set spec = spec #- '{image,image_id}' where id = $1", release)
	inactive := func(name, kind string) (workload, release uuid.UUID) {
		t.Helper()
		workload, release = f.deploy(t, live, name, kind, "f", ids[name], references[name])
		dbtest.Exec(t, f.pool, "update workloads set active_release_id = null where id = $1", workload)
		return workload, release
	}
	workload, release := inactive("running", "function")
	dbtest.Exec(t, f.pool, `insert into containers (workspace_id, state, slots, cpu_millis, memory_bytes, host_id, release_id, workload_id)
		values ($1, 'ready', 1, 100, 100, $2, $3, $4)`, uuid.UUID(live), uuid.UUID(host), release, workload)
	_, release = inactive("previewed", "function")
	dbtest.Exec(t, f.pool, `insert into previews (release_id, workspace_id, user_id, kind, lease_expires_at)
		select $1, workspace_id, user_id, 'function', now() + interval '1 minute' from workspace_members where workspace_id = $2`, release, uuid.UUID(live))
	workload, release = inactive("queued", "function")
	dbtest.Exec(t, f.pool, "insert into tasks (workspace_id, workload_id, release_id, status, max_attempts) values ($1, $2, $3, 'queued', 1)",
		uuid.UUID(live), workload, release)
	_, release = inactive("restorable", "sandbox")
	dbtest.Exec(t, f.pool, `insert into memory_snapshots (workspace_id, release_id, state, size_bytes, sha256, finished_at)
		values ($1, $2, 'available', 1, $3, now())`, uuid.UUID(live), release, hex64("7"))
	dbtest.Exec(t, f.pool, `insert into image_builds (image_digest, state, workspace_id, deadline_at)
		select digest, 'building', $1, now() + interval '1 hour' from images where id = $2`, uuid.UUID(live), ids["building"])
	if err := f.images.RecordUses(ctx, slices.Collect(maps.Values(references))); err != nil {
		t.Fatal(err)
	}
	f.removeWorkspace(t, gone, references["started"])

	f.sweep(t)
	f.sweep(t)
	if got := f.unheld(t); !slices.Equal(got, []string{ids["orphan"]}) {
		t.Fatalf("images in their grace period: %v, want only the orphan %s of %v", got, ids["orphan"], ids)
	}
	for name, reference := range references {
		if !f.stored(t, reference) {
			t.Fatalf("the sweep deleted the shared copy of %q before its grace period ended", name)
		}
	}

	f.passGrace(t)
	f.sweep(t)
	for _, name := range holds {
		kept := dbtest.One[*string](t, f.pool, "select reference from images where id = $1", ids[name])
		if kept == nil || *kept != references[name] || !f.stored(t, references[name]) {
			t.Fatalf("the sweep took the shared copy of the image that is %s", name)
		}
	}
	if f.stored(t, references["orphan"]) {
		t.Fatal("the shared copy of an image nobody holds is still in the registry after its grace period")
	}

	again, err := f.images.Resolve(ctx, live, withEnv("orphan"))
	if err != nil || again.Image.ID != ids["orphan"] || again.Image.Reference != nil || again.Build != nil {
		t.Fatalf("a collected image resolves as %+v %v, want it unbuilt", again, err)
	}
	id, reference := f.built(t, live, host, withEnv("orphan"))
	if got, err := f.images.Deployable(ctx, live, id, new(apitypes.N312)); err != nil || got != reference || !f.stored(t, reference) {
		t.Fatalf("the image built again deploys: %s %v", got, err)
	}
	f.sweep(t)
	if got := f.unheld(t); len(got) != 0 {
		t.Fatalf("images in a grace period once every image is held: %v", got)
	}
}

func TestAnImageResolvedAsItIsCollectedKeepsItsCopy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	gone, back := f.workspace(t, "gone"), f.workspace(t, "back")
	id, reference := f.built(t, gone, f.host(t), numpy())
	f.removeWorkspace(t, gone)
	f.sweep(t)
	f.passGrace(t)

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "select 1 from images where id = $1 for update", id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "insert into workspace_images (workspace_id, image_digest) select $1, digest from images where id = $2", uuid.UUID(back), id); err != nil {
		t.Fatal(err)
	}
	f.sweepWhileCommitting(t, tx)
	if got, err := f.images.Deployable(ctx, back, id, new(apitypes.N312)); err != nil || got != reference || !f.stored(t, reference) {
		t.Fatalf("the sweep collected an image a workspace resolved meanwhile: %s %v", got, err)
	}
	if got := f.unheld(t); len(got) != 0 {
		t.Fatalf("the image held again is still in its grace period: %v", got)
	}
}

func TestADeletedWorkspacesCopiesLeaveTheRegistry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	doomed, kept, host := f.workspace(t, "doomed"), f.workspace(t, "kept"), f.host(t)
	cache := func(ws identity.WorkspaceID) string {
		repository := f.registry + "/lazycloud/cache/" + uuid.UUID(ws).String()
		return repository + "@" + pushRandom(t, repository+":base")
	}
	_, source, reference := f.filesystem(t, doomed, host)
	_, keptSource, keptReference := f.filesystem(t, kept, host)
	for pushed, tag := range map[string]string{source: ":snap", reference: ":mirror"} {
		repository, _, _ := strings.Cut(pushed, "@")
		if err := remote.Delete(mustRef(t, repository+tag), remote.WithContext(ctx)); err != nil {
			t.Fatal(err)
		}
	}
	cached, keptCached := cache(doomed), cache(kept)
	_, shared := f.built(t, doomed, host, numpy())
	if _, err := f.images.Resolve(ctx, kept, numpy()); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := f.images.DeleteWorkspaceImages(ctx, doomed); err != nil {
			t.Fatal(err)
		}
	}
	f.removeWorkspace(t, doomed)
	f.sweep(t)
	for what, gone := range map[string]string{"published filesystem": source, "own build": reference, "build cache": cached} {
		if f.stored(t, gone) {
			t.Fatalf("the deleted workspace's %s is still in the registry", what)
		}
	}
	for what, stays := range map[string]string{
		"published filesystem": keptSource, "own build": keptReference, "build cache": keptCached, "image shared with the deleted workspace": shared,
	} {
		if !f.stored(t, stays) {
			t.Fatalf("another workspace lost its %s to a workspace's deletion", what)
		}
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_reference_deletions"); n != 0 {
		t.Fatalf("%d references are still queued after the sweep", n)
	}
}

func TestAReferencePushedAgainAsTheSweepRunsIsKept(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	repository := f.registry + "/lazycloud/images/" + hex64("a")
	reference := repository + "@" + pushRandom(t, repository+":built")
	dbtest.Exec(t, f.pool, "insert into image_reference_deletions (reference) values ($1)", reference)

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "delete from image_reference_deletions where reference = $1", reference); err != nil {
		t.Fatal(err)
	}
	f.sweepWhileCommitting(t, tx)
	if !f.stored(t, reference) {
		t.Fatal("the sweep deleted a reference that was kept after the sweep listed it")
	}
}
