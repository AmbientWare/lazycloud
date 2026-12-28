package images_test

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing/billingtest"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
)

func TestManagedImageIsConvertedByTheServer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	host := f.host(t)

	const starts = 8
	waits := make(chan images.PlatformWaitError, starts)
	var wg sync.WaitGroup
	for range starts {
		wg.Go(func() {
			_, err := f.images.ManagedPull(t.Context(), host, "3.12")
			var waiting *images.PlatformWaitError
			if !errors.As(err, &waiting) || !errors.Is(err, images.ErrNotReady) {
				t.Errorf("an unconverted managed image is waited for, got %v", err)
				return
			}
			waits <- *waiting
		})
	}
	wg.Wait()
	close(waits)
	seen := map[images.PlatformWaitError]bool{}
	for w := range waits {
		seen[w] = true
	}
	digest, err := remote.Head(mustRef(t, f.registry+"/library/python:3.12-slim"), remote.WithContext(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	source := f.registry + "/library/python@" + digest.Digest.String()
	want := images.PlatformWaitError{Reference: source, Architecture: "amd64"}
	if len(seen) != 1 || !seen[want] {
		t.Fatalf("concurrent first starts waited on %v, want %v", seen, want)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from managed_images"); n != 1 {
		t.Fatalf("%d managed images recorded, want 1", n)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_builds"); n != 0 {
		t.Fatalf("%d builds started for the managed image", n)
	}

	pushRandom(t, f.registry+"/library/python:3.12-slim")
	if err := f.images.ConvertPlatformImage(t.Context(), source, "amd64"); err != nil {
		t.Fatal(err)
	}
	pull, err := f.images.ManagedPull(t.Context(), host, "3.12")
	if err != nil || !strings.HasPrefix(pull.Reference, f.registry+"/lazycloud/platform/") || pull.Platform != "linux/amd64" {
		t.Fatalf("every start pulls the converted copy: %+v %v", pull, err)
	}
	readsOf(t, f.images, pull.Reference, host)
	if _, err := f.images.ManagedPull(t.Context(), host, "3.9"); err == nil {
		t.Fatal("a Python version without a managed image was pulled")
	}
}

func mustRef(t *testing.T, ref string) name.Reference {
	t.Helper()
	parsed, err := name.ParseReference(ref, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func pullImage(t *testing.T, ref string) v1.Image {
	t.Helper()
	img, err := remote.Image(mustRef(t, ref), remote.WithContext(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func (f fixture) pinned(t *testing.T, ws identity.WorkspaceID, tag string) (string, string) {
	t.Helper()
	r, err := f.images.Resolve(t.Context(), ws, numpy())
	if err != nil {
		t.Fatal(err)
	}
	return r.Image.ID, f.registry + "/lazycloud/images/old@" + pushRandom(t, f.registry+"/lazycloud/images/old:"+tag)
}

func (f fixture) conversion(t *testing.T, ws identity.WorkspaceID, id, reference string) uuid.UUID {
	t.Helper()
	_, err := f.images.ConvertedPull(t.Context(), ws, id, reference)
	var waiting *images.BuildWaitError
	if !errors.As(err, &waiting) || !errors.Is(err, images.ErrNotReady) {
		t.Fatalf("want a wait on the conversion, got %v", err)
	}
	return waiting.Build
}

func (f fixture) conversionFailure(t *testing.T, ws identity.WorkspaceID, id, reference string) string {
	t.Helper()
	_, err := f.images.ConvertedPull(t.Context(), ws, id, reference)
	var failed *images.ConversionError
	if !errors.As(err, &failed) {
		t.Fatalf("want a conversion failure, got %v", err)
	}
	return failed.Reason
}

func (f fixture) recover(t *testing.T) {
	t.Helper()
	if err := f.images.Recover(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
}

func TestTransientMirrorFailuresBuildAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	host := f.host(t)
	id, reference := f.pinned(t, ws, "t")
	expire := func(build uuid.UUID) {
		t.Helper()
		if _, err := f.pool.Exec(t.Context(), "update image_builds set deadline_at = now() - interval '1 second' where id = $1", build); err != nil {
			t.Fatal(err)
		}
		f.recover(t)
	}
	unplaced := f.conversion(t, ws, id, reference)
	expire(unplaced)
	first := f.conversion(t, ws, id, reference)
	if first == unplaced {
		t.Fatal("a mirror that never reached a host was not built again")
	}
	retried := 0
	for ; f.conversion(t, ws, id, reference) == first; retried++ {
		container := placeAndStart(t, f, host)
		if _, err := f.images.CompleteBuild(t.Context(), host, container, images.BuildOutcome{Failure: "the store stayed unreachable", Transient: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.execution.ApplyReport(t.Context(), host, execution.ContainerReport{
			Container: container, Phase: execution.ReportExited, ObservedAt: time.Now(), Exit: &execution.ContainerExit{Reason: execution.StopRequested},
		}); err != nil {
			t.Fatal(err)
		}
		f.recover(t)
	}
	second := f.conversion(t, ws, id, reference)
	if retried < 2 {
		t.Fatal("a transient failure was not built again")
	}
	container := placeAndStart(t, f, host)
	expire(second)
	f.conversionFailure(t, ws, id, reference)
	if commands, err := f.execution.HostCommands(t.Context(), host); err != nil || !slices.ContainsFunc(commands.Stop,
		func(stop execution.StopCommand) bool { return stop.Container == container }) {
		t.Fatalf("the host is not told to stop a build past its deadline: %+v %v", commands, err)
	}

	_, content := f.pinned(t, ws, "c")
	f.conversion(t, ws, id, content)
	if _, err := f.images.CompleteBuild(t.Context(), host, placeAndStart(t, f, host), images.BuildOutcome{Failure: "layer 0 is foreign"}); err != nil {
		t.Fatal(err)
	}
	f.conversionFailure(t, ws, id, content)
}

func mirrorOf(t *testing.T, f fixture) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(t.Context(), "select i.id from images i join image_builds b on b.image_digest = i.digest where b.mirror").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestFilesystemImagesPublishConverted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	repo := f.registry + "/lazycloud/filesystems/" + uuid.UUID(ws).String()
	pushed := repo + "@" + pushRandom(t, repo+":snap")
	id, err := f.images.RegisterFilesystem(t.Context(), ws, pushed, "amd64", new(apitypes.N312))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.images.Deployable(t.Context(), ws, id, new(apitypes.N312)); !errors.Is(err, images.ErrNotReady) {
		t.Fatalf("an unconverted filesystem image deploys: %v", err)
	}
	if prepared, err := f.images.Prepare(t.Context(), ws, id); err != nil || prepared.Build == nil {
		t.Fatalf("preparing an unconverted filesystem image gives its conversion to follow: %+v %v", prepared, err)
	}
	if again, err := f.images.RegisterFilesystem(t.Context(), ws, pushed, "amd64", new(apitypes.N312)); err != nil || again != id ||
		dbtest.One[int](t, f.pool, "select count(*) from image_builds where state = 'building'") != 1 {
		t.Fatalf("registering again joins the one build: %s %v", again, err)
	}
	host := f.host(t)
	repository := f.workspaceImageRepository(t, ws, id)
	digest := pushImage(t, repository+":mirror", pullImage(t, pushed))
	f.publish(t, host, placeAndStart(t, f, host), repository, digest)
	if ref, err := f.images.Deployable(t.Context(), ws, id, new(apitypes.N312)); err != nil || ref != repository+"@"+digest {
		t.Fatalf("the converted filesystem image deploys: %s %v", ref, err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_layers where workspace_id is distinct from $1", uuid.UUID(ws)); n != 0 {
		t.Fatalf("%d of the filesystem's pairs serve other workspaces", n)
	}
}

func TestPinnedReferencesConvertOnceOrFailTyped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	host := f.host(t)
	id, reference := f.pinned(t, ws, "first")
	if _, err := f.pool.Exec(t.Context(), "update images set reference = $1, ready_at = now() where id = $2", reference, id); err != nil {
		t.Fatal(err)
	}
	if image, err := f.images.Get(t.Context(), ws, id); err != nil || image.Reference != nil {
		t.Fatalf("an unconverted image reads as unpublished: %+v %v", image, err)
	}
	_, err := f.images.Deployable(t.Context(), ws, id, new(apitypes.N312))
	var deploying *images.BuildWaitError
	if !errors.As(err, &deploying) || !errors.Is(err, images.ErrNotReady) {
		t.Fatalf("deploying an unconverted reference waits for its conversion: %v", err)
	}
	if requested, err := f.images.Build(t.Context(), ws, numpy(), false); err != nil || requested.Build == nil || requested.Build.ID != deploying.Build {
		t.Fatalf("a build request joins the conversion: %+v %v", requested, err)
	}

	const starts = 6
	builds := make(chan uuid.UUID, starts)
	var wg sync.WaitGroup
	for range starts {
		wg.Go(func() {
			_, err := f.images.ConvertedPull(t.Context(), ws, id, reference)
			var waiting *images.BuildWaitError
			if !errors.As(err, &waiting) {
				t.Errorf("an unconverted reference is waited for, got %v", err)
				return
			}
			builds <- waiting.Build
		})
	}
	wg.Wait()
	close(builds)
	seen := map[uuid.UUID]bool{}
	for id := range builds {
		seen[id] = true
	}
	if len(seen) != 1 || !seen[deploying.Build] || dbtest.One[int](t, f.pool, "select count(*) from containers where image_build_id is not null") != 1 {
		t.Fatalf("concurrent starts and the deploy waited on builds %v and %s", seen, deploying.Build)
	}

	original := pullImage(t, reference)
	repository := f.imageRepository(t, mirrorOf(t, f))
	f.publish(t, host, placeAndStart(t, f, host), repository, pushImage(t, repository+":mirror", original))
	if _, err := f.pool.Exec(t.Context(), "update image_layers set unreferenced_since = now() - interval '25 hours'"); err != nil {
		t.Fatal(err)
	}
	pull, err := f.images.ConvertedPull(t.Context(), ws, id, reference)
	if err != nil || pull.Reference != reference {
		t.Fatalf("the start pulls the pinned reference once converted: %+v %v", pull, err)
	}
	if reads := readsOf(t, f.images, reference, host); len(reads.Layers) != len(diffIDs(t, original)) || reads.Layers[0].DiffID != diffIDs(t, original)[0] {
		t.Fatalf("the pinned reference reads the mirror's layers: %+v", reads)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_layers where unreferenced_since is not null"); n != 0 {
		t.Fatalf("%d adopted layers are still in their grace period", n)
	}
	if prepared, err := f.images.Prepare(t.Context(), ws, id); err != nil || prepared.Build != nil || prepared.Image.Reference == nil {
		t.Fatalf("a converted image prepares at once: %+v %v", prepared, err)
	}
	if ref, err := f.images.Deployable(t.Context(), ws, id, new(apitypes.N312)); err != nil || ref != reference {
		t.Fatalf("the converted reference deploys: %s %v", ref, err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_builds"); n != 1 {
		t.Fatalf("%d builds ran, want the one mirror and never the image's steps", n)
	}

	_, failing := f.pinned(t, ws, "second")
	f.conversion(t, ws, id, failing)
	if _, err := f.images.CompleteBuild(t.Context(), host, placeAndStart(t, f, host), images.BuildOutcome{Failure: "registry gone"}); err != nil {
		t.Fatal(err)
	}
	if reason := f.conversionFailure(t, ws, id, failing); !strings.Contains(reason, "registry gone") {
		t.Fatalf("a failed conversion ends the wait with its reason, got %q", reason)
	}
}

func (f fixture) connect(t *testing.T, ws identity.WorkspaceID) compute.HostID {
	t.Helper()
	var host uuid.UUID
	if err := f.pool.QueryRow(t.Context(), `
with owner as (insert into users (email) values ('owner-' || $1::text || '@example.com') returning id),
     conn as (insert into cloud_connections (account_id, aws_account_id, phase) select id, '123456789012', 'ready' from owner returning id),
     ws as (update workspaces set connection_id = (select id from conn) where id = $1::uuid)
insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, last_seen_at, kind, connection_id)
select 'c', sha256(gen_random_uuid()::text::bytea), 'online', 8000, 1::bigint << 34, now() + interval '1 hour', 'connection', id from conn
returning id`, uuid.UUID(ws)).Scan(&host); err != nil {
		t.Fatal(err)
	}
	return compute.HostID(host)
}

func TestSharedMirrorsAreThePlatformsWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a, b := f.workspace(t, "a"), f.workspace(t, "b")
	host := f.host(t)
	if _, err := f.pool.Exec(ctx, `
update billing_accounts set complimentary_since = null, payment_method_attached_at = null;
update billing_balances set balance_nanos = 0`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.images.Build(ctx, a, numpy(), false); apitypes.CodeOf(err) != apitypes.PaymentRequired {
		t.Fatalf("the account may start no work of its own: %v", err)
	}
	r, err := f.images.Resolve(ctx, a, numpy())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.images.Resolve(ctx, b, numpy()); err != nil {
		t.Fatal(err)
	}
	stored := f.registry + "/library/python@" + pushRandom(t, f.registry+"/library/python:stored")
	if _, err := f.pool.Exec(ctx, "update images set reference = $1, ready_at = now() where id = $2", stored, r.Image.ID); err != nil {
		t.Fatal(err)
	}
	build := f.conversion(t, a, r.Image.ID, stored)
	if f.conversion(t, b, r.Image.ID, stored) != build {
		t.Fatal("another workspace does not join the shared mirror")
	}

	container := placeAndStart(t, f, host)
	billingtest.Meter(t, f.pool)
	if n := dbtest.One[int](t, f.pool, "select coalesce(sum(live_containers), 0)::int from billing_balances"); n != 0 {
		t.Fatalf("accounts hold %d live containers for the mirror", n)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from usage_cursors where source_id = $1", container); n != 0 {
		t.Fatal("the mirror's container is metered")
	}

	if _, err := f.execution.ApplyReport(ctx, host, execution.ContainerReport{
		Container: container, Phase: execution.ReportExited, ObservedAt: time.Now(),
		Exit: &execution.ContainerExit{Reason: execution.StopCrashed, Message: "the builder crashed"},
	}); err != nil {
		t.Fatal(err)
	}
	f.recover(t)
	if f.conversion(t, b, r.Image.ID, stored) != build {
		t.Fatal("the retry failed the mirror for every workspace")
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from containers where image_build_id = $1 and state = 'pending'", build); n != 1 {
		t.Fatalf("%d retry containers, want 1", n)
	}
}
