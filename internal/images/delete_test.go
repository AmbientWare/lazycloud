package images_test

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
)

func (f fixture) stored(t *testing.T, reference string) bool {
	t.Helper()
	_, err := remote.Head(mustRef(t, reference), remote.WithContext(t.Context()))
	var refused *transport.Error
	if errors.As(err, &refused) && refused.StatusCode == http.StatusNotFound {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func (f fixture) sweep(t *testing.T) {
	t.Helper()
	if err := f.images.SweepLayers(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) built(t *testing.T, ws identity.WorkspaceID, host compute.HostID, def apitypes.ImageDefinition) (id, reference string) {
	t.Helper()
	r, container := f.startBuild(t, ws, def, host)
	repository := f.imageRepository(t, r.Image.ID)
	digest := pushRandom(t, repository+":built")
	f.publish(t, host, container, repository, digest)
	return r.Image.ID, repository + "@" + digest
}

func (f fixture) filesystem(t *testing.T, ws identity.WorkspaceID, host compute.HostID) (id, source, reference string) {
	t.Helper()
	repo := f.registry + "/lazycloud/filesystems/" + uuid.UUID(ws).String()
	source = repo + "@" + pushRandom(t, repo+":snap")
	id, err := f.images.RegisterFilesystem(t.Context(), ws, source, "amd64", new(apitypes.N312))
	if err != nil {
		t.Fatal(err)
	}
	repository := f.workspaceImageRepository(t, ws, id)
	digest := pushImage(t, repository+":mirror", pullImage(t, source))
	f.publish(t, host, placeAndStart(t, f, host), repository, digest)
	return id, source, repository + "@" + digest
}

func (f fixture) deploy(t *testing.T, ws identity.WorkspaceID, app, kind, name, id, reference string) (workload, release uuid.UUID) {
	t.Helper()
	appID := dbtest.One[uuid.UUID](t, f.pool, "insert into apps (workspace_id, name, state) values ($1, $2, 'active') returning id", uuid.UUID(ws), app)
	workload = dbtest.One[uuid.UUID](t, f.pool, "insert into workloads (app_id, kind, name, desired_state) values ($1, $2, $3, 'active') returning id", appID, kind, name)
	release = dbtest.One[uuid.UUID](t, f.pool, `insert into releases (workload_id, version, spec, spec_digest, source_sha256)
		values ($1, 1, jsonb_build_object('image', jsonb_build_object('image_id', $2::text, 'reference', $3::text)), sha256('s'::bytea), sha256('s'::bytea))
		returning id`, workload, id, reference)
	dbtest.Exec(t, f.pool, "update workloads set active_release_id = $1 where id = $2", release, workload)
	return workload, release
}

func TestADeletedImageLeavesItsWorkspaceAndStaysForOthers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a, b := f.workspace(t, "a"), f.workspace(t, "b")
	id, reference := f.built(t, a, f.host(t), numpy())
	if _, err := f.images.Resolve(ctx, b, numpy()); err != nil {
		t.Fatal(err)
	}
	if err := f.images.Delete(ctx, b, "img_"+strings.Repeat("0", 24)); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("an image the workspace never resolved is deleted: %v", err)
	}

	if err := f.images.Delete(ctx, a, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.images.Get(ctx, a, id); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("the workspace still reads the image it deleted: %v", err)
	}
	if _, err := f.images.Deployable(ctx, a, id, new(apitypes.N312)); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("the workspace still deploys the image it deleted: %v", err)
	}
	if err := f.images.Delete(ctx, a, id); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("an image is deleted twice: %v", err)
	}
	f.sweep(t)
	if got, err := f.images.Deployable(ctx, b, id, new(apitypes.N312)); err != nil || got != reference || !f.stored(t, reference) {
		t.Fatalf("another workspace lost the image one workspace deleted: %s %v", got, err)
	}
	again, err := f.images.Resolve(ctx, a, numpy())
	if err != nil || again.Image.ID != id || again.Image.Reference == nil {
		t.Fatalf("resolving the definition again holds the image again: %+v %v", again, err)
	}
}

func TestAnImageInUseIsNotDeleted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ws, host := f.workspace(t, "a"), f.host(t)
	r, container := f.startBuild(t, ws, numpy(), host)
	id := r.Image.ID
	refused := func(when, names string) {
		t.Helper()
		err := f.images.Delete(ctx, ws, id)
		if apitypes.CodeOf(err) != apitypes.Conflict || !strings.Contains(err.Error(), names) {
			t.Fatalf("%s: want a conflict naming %q, got %v", when, names, err)
		}
		if _, err := f.images.Get(ctx, ws, id); err != nil {
			t.Fatalf("%s: the refused delete took the image: %v", when, err)
		}
	}
	refused("its build runs", "build "+r.Build.ID.String())

	repository := f.imageRepository(t, id)
	reference := repository + "@" + pushRandom(t, repository+":built")
	f.publish(t, host, container, repository, digestOf(reference))
	workload, release := f.deploy(t, ws, "thumbs", "function", "resize", id, reference)
	refused("a function deploys it", "function resize in app thumbs")

	running := dbtest.One[uuid.UUID](t, f.pool, `insert into containers (workspace_id, state, slots, cpu_millis, memory_bytes, host_id, release_id, workload_id)
		values ($1, 'ready', 1, 100, 100, $2, $3, $4) returning id`, uuid.UUID(ws), uuid.UUID(host), release, workload)
	refused("a container runs it", "container "+running.String())

	dbtest.Exec(t, f.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", running)
	next := dbtest.One[uuid.UUID](t, f.pool, `insert into releases (workload_id, version, spec, spec_digest, source_sha256)
		values ($1, 2, '{}', sha256('t'::bytea), sha256('t'::bytea)) returning id`, workload)
	dbtest.Exec(t, f.pool, "update workloads set active_release_id = $1 where id = $2", next, workload)
	snapshot := dbtest.One[uuid.UUID](t, f.pool, `insert into memory_snapshots (workspace_id, release_id, state)
		values ($1, $2, 'pending') returning id`, uuid.UUID(ws), release)
	refused("a memory snapshot is uploading", "memory snapshot "+snapshot.String())
	dbtest.Exec(t, f.pool, "update memory_snapshots set state = 'available', size_bytes = 1, sha256 = $2, finished_at = now() where id = $1", snapshot, hex64("7"))
	refused("a memory snapshot of it can be restored", "memory snapshot "+snapshot.String())

	dbtest.Exec(t, f.pool, "update workloads set desired_state = 'deleted', deleted_at = now() where id = $1", workload)
	if err := f.images.Delete(ctx, ws, id); err != nil {
		t.Fatalf("an image nothing can start is not deleted: %v", err)
	}
}

func TestAnExpiredPreviewHoldsNoImageOfADeletedApp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ws := f.workspace(t, "a")
	id, reference := f.built(t, ws, f.host(t), numpy())
	workload, release := f.deploy(t, ws, "thumbs", "function", "resize", id, reference)
	dbtest.Exec(t, f.pool, "update workloads set active_release_id = null where id = $1", workload)
	dbtest.Exec(t, f.pool, `insert into previews (release_id, workspace_id, user_id, kind, lease_expires_at)
		select $1, workspace_id, user_id, 'function', now() + interval '1 minute' from workspace_members where workspace_id = $2`, release, uuid.UUID(ws))
	dbtest.Exec(t, f.pool, "update apps set state = 'deleted' where id = (select app_id from workloads where id = $1)", workload)
	if err := f.images.Delete(ctx, ws, id); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("an image a live preview runs is deleted: %v", err)
	}

	dbtest.Exec(t, f.pool, "update previews set lease_expires_at = now() - interval '1 second' where release_id = $1", release)
	if err := f.images.Delete(ctx, ws, id); err != nil {
		t.Fatalf("a preview whose lease expired without a stop still holds its image: %v", err)
	}
}

func digestOf(reference string) string {
	_, digest, _ := strings.Cut(reference, "@")
	return digest
}

func TestADeletedImagesOwnCopiesLeaveTheRegistry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ws, host := f.workspace(t, "a"), f.host(t)
	id, source, reference := f.filesystem(t, ws, host)

	dbtest.Exec(t, f.pool, "delete from image_reference_layers where reference = $1", reference)
	_, err := f.images.Deployable(ctx, ws, id, new(apitypes.N312))
	var waiting *images.BuildWaitError
	if !errors.As(err, &waiting) {
		t.Fatalf("want a wait on the mirror, got %v", err)
	}
	build, err := f.images.GetBuild(ctx, nil, ws, waiting.Build, 0)
	if err != nil {
		t.Fatal(err)
	}
	mirrorRepository := f.workspaceImageRepository(t, ws, build.ImageID)
	mirror := mirrorRepository + "@" + pushImage(t, mirrorRepository+":mirror", pullImage(t, reference))
	f.publish(t, host, placeAndStart(t, f, host), mirrorRepository, digestOf(mirror))
	if got, err := f.images.Deployable(ctx, ws, id, new(apitypes.N312)); err != nil || got != reference {
		t.Fatalf("the mirrored image deploys: %s %v", got, err)
	}

	workload, release := f.deploy(t, ws, "lab", "sandbox", "box", id, reference)
	dbtest.Exec(t, f.pool, "update workloads set active_release_id = null where id = $1", workload)
	if err := f.images.Delete(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from workspace_images where workspace_id = $1", uuid.UUID(ws)); n != 0 {
		t.Fatalf("the workspace holds %d images after deleting its one, a mirror of it among them", n)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_reference_uses where reference = any($1)", []string{reference, mirror}); n != 0 {
		t.Fatalf("%d of the deleted image's references keep their layers through a grace period", n)
	}

	dbtest.Exec(t, f.pool, "update workloads set active_release_id = $1 where id = $2", release, workload)
	f.sweep(t)
	if !f.stored(t, reference) || f.stored(t, source) || f.stored(t, mirror) {
		t.Fatalf("stored after a sweep with the image pinned: its copy %t (want true), the published filesystem %t and the mirror %t (want false)",
			f.stored(t, reference), f.stored(t, source), f.stored(t, mirror))
	}
	dbtest.Exec(t, f.pool, "update workloads set active_release_id = null where id = $1", workload)
	f.sweep(t)
	if f.stored(t, reference) || dbtest.One[int](t, f.pool, "select count(*) from image_reference_deletions") != 0 {
		t.Fatal("the deleted image's own copy is still in the registry, or still queued")
	}
	f.sweep(t)
}

func TestAFilesystemPublishedAgainIsKept(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ws, host := f.workspace(t, "a"), f.host(t)
	id, source, reference := f.filesystem(t, ws, host)
	if err := f.images.Delete(ctx, ws, id); err != nil {
		t.Fatal(err)
	}
	again, err := f.images.RegisterFilesystem(ctx, ws, source, "amd64", new(apitypes.N312))
	if err != nil || again != id {
		t.Fatalf("publishing the same filesystem again: %s %v", again, err)
	}
	repository, _, _ := strings.Cut(reference, "@")
	f.publish(t, host, placeAndStart(t, f, host), repository, digestOf(reference))
	f.sweep(t)
	if !f.stored(t, source) || !f.stored(t, reference) {
		t.Fatal("the sweep deleted a filesystem image that was published again after its deletion")
	}
	if got, err := f.images.Deployable(ctx, ws, id, new(apitypes.N312)); err != nil || got != reference {
		t.Fatalf("the image published again deploys: %s %v", got, err)
	}
}

func TestImagesAreListedNewestFirstWithoutThePlatformsMirrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ws, other, host := f.workspace(t, "a"), f.workspace(t, "b"), f.host(t)
	built, pinned := f.pinned(t, ws, "first")
	f.conversion(t, ws, built, pinned)
	placeAndStart(t, f, host)
	env, err := f.images.Resolve(ctx, ws, withEnv("x"))
	if err != nil {
		t.Fatal(err)
	}
	filesystem, _, _ := f.filesystem(t, ws, host)
	if n := dbtest.One[int](t, f.pool, "select count(*) from workspace_images where workspace_id = $1 and kind = 'mirror'", uuid.UUID(ws)); n != 1 {
		t.Fatalf("the workspace holds %d mirrors, want the one of its pinned reference", n)
	}

	first, next, err := f.images.List(ctx, ws, "", 2)
	if err != nil || len(first) != 2 || next == "" {
		t.Fatalf("first page: %+v %q %v", first, next, err)
	}
	rest, end, err := f.images.List(ctx, ws, next, 2)
	if err != nil || len(rest) != 1 || end != "" {
		t.Fatalf("second page: %+v %q %v", rest, end, err)
	}
	listed := slices.Concat(first, rest)
	kinds := map[string]apitypes.ImageKind{}
	for n, image := range listed {
		kinds[image.ID] = image.Kind
		if n > 0 && image.CreatedAt.After(listed[n-1].CreatedAt) {
			t.Fatalf("image %d is newer than the one before it", n)
		}
	}
	want := map[string]apitypes.ImageKind{built: apitypes.Built, env.Image.ID: apitypes.Built, filesystem: apitypes.Filesystem}
	if len(kinds) != len(want) || kinds[built] != want[built] || kinds[env.Image.ID] != want[env.Image.ID] || kinds[filesystem] != want[filesystem] {
		t.Fatalf("listed %v, want %v", kinds, want)
	}
	if ready := slices.IndexFunc(listed, func(i images.Image) bool { return i.ID == filesystem }); listed[ready].Reference == nil {
		t.Fatal("the published filesystem image is listed as not ready")
	}
	if none, _, err := f.images.List(ctx, other, "", 2); err != nil || len(none) != 0 {
		t.Fatalf("another workspace lists these images: %+v %v", none, err)
	}
	if _, _, err := f.images.List(ctx, ws, "not-a-cursor", 2); !errors.Is(err, apitypes.ErrInvalidCursor) {
		t.Fatalf("a cursor that was never issued: %v", err)
	}
}

func TestAnImageKeepsEveryRebuildUntilDeletion(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws, host := f.workspace(t, "a"), f.host(t)
	id, shared := f.built(t, ws, host, numpy())
	repo := f.workspaceImageRepository(t, ws, id)
	var own []string
	for range 2 {
		if _, err := f.images.Build(t.Context(), ws, numpy(), true); err != nil {
			t.Fatal(err)
		}
		digest := pushRandom(t, repo+":rebuilt")
		f.publish(t, host, placeAndStart(t, f, host), repo, digest)
		own = append(own, repo+"@"+digest)
	}
	f.sweep(t)
	for _, ref := range own {
		if !f.stored(t, ref) {
			t.Fatalf("lost rebuilt image %s before deletion", ref)
		}
	}
	if err := f.images.Delete(t.Context(), ws, id); err != nil {
		t.Fatal(err)
	}
	f.sweep(t)
	for _, ref := range own {
		if f.stored(t, ref) {
			t.Fatalf("rebuilt image %s survived deletion", ref)
		}
	}
	if !f.stored(t, shared) {
		t.Fatal("deleting a rebuild also deleted the shared image")
	}
}
