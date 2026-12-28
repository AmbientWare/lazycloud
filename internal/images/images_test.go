package images_test

import (
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/scheduling"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func pushRandom(t *testing.T, ref string) string {
	t.Helper()
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	return pushImage(t, ref, img)
}

type fixture struct {
	pool      *pgxpool.Pool
	images    *images.Images
	execution *execution.Execution
	secrets   *secrets.Secrets
	storage   *storage.Storage
	registry  string
	listener  *database.Listener
}

func newImages(t *testing.T, pool *pgxpool.Pool, exec *execution.Execution, vault *secrets.Secrets, store *storage.Storage, cfg images.Config) *images.Images {
	t.Helper()
	im, err := images.NewImages(pool, exec, vault, store, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return im
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	registry := testkit.ImageRegistry(t)
	pool := dbtest.New(t)
	exec := execution.NewExecution(pool)
	vault := secretstest.New(t, pool)
	store := storage.NewStorage(pool, storagetest.Config(t), compute.NewCompute(pool, nil, compute.Config{}))
	im := newImages(t, pool, exec, vault, store, images.Config{
		PlatformTransferBackoff: images.PlatformTransferBackoff,
		Registry:                registry, Repository: "lazycloud", Insecure: true,
		ManagedBase: registry + "/library/python:{version}-slim",
	})
	pushRandom(t, registry+"/library/python:3.12-slim")
	listener := dbtest.NewListener(t, pool, database.ChannelImageBuild, database.ChannelImageBuildLog)
	return fixture{pool: pool, images: im, execution: exec, secrets: vault, storage: store, registry: registry, listener: listener}
}

func (f fixture) workspace(t *testing.T, name string) identity.WorkspaceID {
	t.Helper()
	id := dbtest.NewWorkspace(t, f.pool, name)
	dbtest.OwnWorkspaces(t, f.pool)
	return identity.WorkspaceID(id)
}

func (f fixture) host(t *testing.T) compute.HostID {
	t.Helper()
	return compute.HostID(dbtest.NewHost(t, f.pool, 8000, 1<<35))
}

func (f fixture) imageRepository(t *testing.T, id string) string {
	t.Helper()
	var digest string
	if err := f.pool.QueryRow(t.Context(), "select encode(digest, 'hex') from images where id = $1", id).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	return f.registry + "/lazycloud/images/" + digest
}

func (f fixture) workspaceImageRepository(t *testing.T, workspace identity.WorkspaceID, id string) string {
	t.Helper()
	shared := f.imageRepository(t, id)
	return f.registry + "/lazycloud/workspace-images/" + uuid.UUID(workspace).String() + "/" + shared[strings.LastIndex(shared, "/")+1:]
}

func numpy() apitypes.ImageDefinition {
	return apitypes.ImageDefinition{PythonVersion: new("3.12"), PythonPackages: &[]string{"numpy"}}
}

func TestEqualDefinitionsShareOneImageAuthorizedPerWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a, b, c := f.workspace(t, "a"), f.workspace(t, "b"), f.workspace(t, "c")

	plain, err := f.images.Resolve(t.Context(), a, apitypes.ImageDefinition{PythonVersion: new("3.12")})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Image.Reference != nil {
		t.Fatalf("a definition that only names its base still builds, to convert its layers: %v", *plain.Image.Reference)
	}
	joined := make([]images.Resolution, 8)
	var wg sync.WaitGroup
	for n := range joined {
		wg.Go(func() {
			r, err := f.images.Build(t.Context(), []identity.WorkspaceID{a, b}[n%2], numpy(), false)
			if err != nil {
				t.Error(err)
			}
			joined[n] = r
		})
	}
	wg.Wait()
	first := joined[0]
	for _, r := range joined {
		if r.Build == nil || r.Image.ID != first.Image.ID || r.Build.ID != first.Build.ID {
			t.Fatalf("builds of one definition at once share one image and one build: %+v %+v", first, r)
		}
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from containers where image_build_id is not null"); n != 1 {
		t.Fatalf("one build has %d containers", n)
	}
	if _, err := f.images.Get(t.Context(), c, first.Image.ID); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("a workspace that never resolved the image cannot read it: %v", err)
	}
	if _, err := f.images.GetBuild(t.Context(), f.listener, c, first.Build.ID, 0); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("nor its build: %v", err)
	}
	other := numpy()
	other.Env = &map[string]string{"MODE": "fast"}
	changed, err := f.images.Resolve(t.Context(), a, other)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Image.ID == first.Image.ID {
		t.Fatal("a different definition is a different image")
	}
}

func TestAReleaseRetaggingTheManagedBaseKeepsImageIdentities(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	var ids, sources []string
	for _, release := range []string{"1.0.0", "1.0.1"} {
		if err := remote.Write(mustRef(t, f.registry+"/release/python:3.12-"+release), img, remote.WithContext(t.Context())); err != nil {
			t.Fatal(err)
		}
		im := newImages(t, f.pool, f.execution, f.secrets, f.storage, images.Config{
			PlatformTransferBackoff: images.PlatformTransferBackoff,
			Registry:                f.registry, Repository: "lazycloud", Insecure: true,
			ManagedBase: f.registry + "/release/python:{version}-" + release,
		})
		resolved, err := im.Resolve(t.Context(), ws, numpy())
		if err != nil {
			t.Fatal(err)
		}
		source, err := im.ManagedSource(t.Context(), "3.12")
		if err != nil {
			t.Fatal(err)
		}
		ids, sources = append(ids, resolved.Image.ID), append(sources, source)
	}
	if ids[0] != ids[1] {
		t.Fatalf("the release tag changed the image: %v", ids)
	}
	if sources[0] != sources[1] || strings.Contains(sources[0], ":3.12-") {
		t.Fatalf("the managed sources name the release: %v", sources)
	}
}

func placeAndStart(t *testing.T, f fixture, host compute.HostID) execution.ContainerID {
	t.Helper()
	if _, err := scheduling.NewScheduling(f.pool, f.execution, slog.New(slog.DiscardHandler)).Place(t.Context()); err != nil {
		t.Fatal(err)
	}
	starts, err := f.execution.BuildStarts(t.Context(), host)
	if err != nil || len(starts) != 1 {
		t.Fatalf("want one build start on the host, got %v %v", starts, err)
	}
	if _, err := f.execution.ApplyReport(t.Context(), host, execution.ContainerReport{
		Container: starts[0].Container, Phase: execution.ReportReady, ObservedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return starts[0].Container
}

func TestCompletedBuildPublishesOnlyAPushedDigest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	host := f.host(t)
	r, err := f.images.Build(t.Context(), ws, numpy(), false)
	if err != nil {
		t.Fatal(err)
	}
	container := placeAndStart(t, f, host)
	build, err := f.images.GetBuild(t.Context(), f.listener, ws, r.Build.ID, 0)
	if err != nil || build.Phase != images.PhaseBuilding {
		t.Fatalf("a ready build container is building: %+v %v", build, err)
	}
	if err := f.images.AppendLogs(t.Context(), host, container, []images.LogLine{{Data: "#5 [2/2] RUN pip install numpy", Time: time.Now()}}); err != nil {
		t.Fatal(err)
	}

	missing := "sha256:" + strings.Repeat("ab", 32)
	if _, err := f.images.CompleteBuild(t.Context(), host, container, images.BuildOutcome{Digest: missing}); err == nil {
		t.Fatal("a digest the registry does not hold is rejected")
	}
	if _, err := f.images.CompleteBuild(t.Context(), f.host(t), container, images.BuildOutcome{Digest: missing}); !errors.Is(err, execution.ErrNotAssigned) {
		t.Fatalf("another host cannot complete the build: %v", err)
	}
	if _, err := f.images.CompleteBuild(t.Context(), host, container,
		images.BuildOutcome{Digest: pushRandom(t, f.registry+"/lazycloud/images:upload")}); err == nil {
		t.Fatal("a digest pushed outside the image's repository is rejected")
	}
	repository := f.imageRepository(t, r.Image.ID)
	digest := pushRandom(t, repository+":upload")
	f.publish(t, host, container, repository, digest)
	image, err := f.images.Get(t.Context(), ws, r.Image.ID)
	if err != nil || image.Reference == nil || *image.Reference != repository+"@"+digest {
		t.Fatalf("the image is published by digest: %+v %v", image, err)
	}
	if _, err := f.images.CompleteBuild(t.Context(), host, container, images.BuildOutcome{Failure: "late"}); !errors.Is(err, images.ErrStaleBuild) {
		t.Fatalf("a late outcome is stale: %v", err)
	}
	var lines []string
	if err := f.images.StreamLogs(t.Context(), f.listener, ws, r.Build.ID, 0, true, time.Second, func(batch []images.LogEntry) error {
		for _, e := range batch {
			lines = append(lines, e.Data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0] != "#5 [2/2] RUN pip install numpy" {
		t.Fatalf("a followed log of a finished build ends with its lines, got %q", lines)
	}
	again, err := f.images.Build(t.Context(), ws, numpy(), false)
	if err != nil || again.Build != nil || again.Image.Reference == nil {
		t.Fatalf("a ready image is not built again: %+v %v", again, err)
	}
	var credentials *string
	if err := f.pool.QueryRow(t.Context(), "select registry_auth::text from image_builds where id = $1", r.Build.ID).Scan(&credentials); err != nil || credentials != nil {
		t.Fatalf("registry logins are cleared when a build ends: %v %v", credentials, err)
	}
}

func TestLostBuildContainerRetriesOnceThenFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	host := f.host(t)
	logger := slog.New(slog.DiscardHandler)
	r, err := f.images.Build(t.Context(), ws, numpy(), false)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		container := placeAndStart(t, f, host)
		if _, err := f.execution.ApplyReport(t.Context(), host, execution.ContainerReport{
			Container: container, Phase: execution.ReportExited, ObservedAt: time.Now(),
			Exit: &execution.ContainerExit{Reason: execution.StopCrashed, Message: "builder died"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.images.Recover(t.Context(), logger); err != nil {
			t.Fatal(err)
		}
		build, err := f.images.GetBuild(t.Context(), f.listener, ws, r.Build.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		want := images.BuildBuilding
		if attempt == 2 {
			want = images.BuildFailed
		}
		if build.Status != want || build.Attempt != 2 {
			t.Fatalf("after loss %d: %+v", attempt, build)
		}
		if attempt == 2 && !strings.Contains(build.Failure, "builder died") {
			t.Fatalf("the failure names the last loss: %q", build.Failure)
		}
	}
	next, err := f.images.Build(t.Context(), ws, numpy(), false)
	if err != nil || next.Build == nil || next.Build.ID == r.Build.ID {
		t.Fatalf("a failed build does not block a new one: %+v %v", next, err)
	}
}

func TestDeployableNeedsAReadyImageForTheRuntime(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	plain, err := f.images.Build(t.Context(), ws, apitypes.ImageDefinition{PythonVersion: new("3.12")}, false)
	if err != nil {
		t.Fatal(err)
	}
	repository := f.imageRepository(t, plain.Image.ID)
	digest := pushRandom(t, repository+":plain")
	host := f.host(t)
	f.publish(t, host, placeAndStart(t, f, host), repository, digest)
	if ref, err := f.images.Deployable(t.Context(), ws, plain.Image.ID, new(apitypes.N312)); err != nil || ref != repository+"@"+digest {
		t.Fatal(ref, err)
	}
	if _, err := f.images.Deployable(t.Context(), ws, plain.Image.ID, new(apitypes.N311)); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("a runtime of another Python version is rejected: %v", err)
	}
	if _, err := f.images.Deployable(t.Context(), ws, plain.Image.ID, nil); err != nil {
		t.Fatalf("a workload that needs no Python runs on an image that has it: %v", err)
	}
	published := f.images.FilesystemRepository(ws)
	bare, err := f.images.RegisterFilesystem(t.Context(), ws, published+"@"+pushRandom(t, published+":bare"), "amd64", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.images.Deployable(t.Context(), ws, bare, new(apitypes.N312)); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("an image without Python is rejected for a workload with it: %v", err)
	}
	built, err := f.images.Resolve(t.Context(), ws, numpy())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.images.Deployable(t.Context(), ws, built.Image.ID, new(apitypes.N312)); !errors.Is(err, images.ErrNotReady) {
		t.Fatalf("an unbuilt image cannot deploy: %v", err)
	}
}

func TestDefinitionsNeedReadableInputs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := f.workspace(t, "a")
	missingBase := apitypes.ImageDefinition{PythonVersion: new("3.11")}
	if _, err := f.images.Resolve(t.Context(), ws, missingBase); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("a base that does not exist is rejected: %v", err)
	}
	context := apitypes.ImageDefinition{PythonVersion: new("3.12"), Context: &apitypes.SourceRef{Sha256: strings.Repeat("0", 64)}}
	if _, err := f.images.Resolve(t.Context(), ws, context); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("a context the workspace did not upload is rejected: %v", err)
	}
	for _, model := range []string{"A100", "any"} {
		gpu := apitypes.ImageDefinition{PythonVersion: new("3.12"), Gpu: new(model)}
		if _, err := f.images.Resolve(t.Context(), ws, gpu); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Fatalf("a GPU build names one model, not %q: %v", model, err)
		}
	}
	secret := apitypes.ImageDefinition{PythonVersion: new("3.12"), Secrets: &[]string{"TOKEN"}}
	if _, err := f.images.Resolve(t.Context(), ws, secret); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("a secret the workspace does not have is rejected: %v", err)
	}
	unreachable := newImages(t, f.pool, f.execution, f.secrets, f.storage, images.Config{
		PlatformTransferBackoff: images.PlatformTransferBackoff,
		Registry:                "127.0.0.1:1", Repository: "lazycloud", Insecure: true, ManagedBase: "127.0.0.1:1/library/python:{version}-slim",
	})
	if _, err := unreachable.Resolve(t.Context(), ws, apitypes.ImageDefinition{PythonVersion: new("3.12")}); !errors.Is(err, images.ErrRegistryUnavailable) {
		t.Fatalf("an unreachable registry is unavailable, not invalid: %v", err)
	}
}

func withSecret() apitypes.ImageDefinition {
	return apitypes.ImageDefinition{PythonVersion: new("3.12"), Commands: &[]string{`test -n "$TOKEN"`}, Secrets: &[]string{"TOKEN", "TOKEN"}}
}

func TestBuildSecretsAreMountedAndKeyTheImage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a, b := f.workspace(t, "a"), f.workspace(t, "b")
	const value = "s3cr3t-token-value"
	for _, ws := range []identity.WorkspaceID{a, b} {
		if _, err := f.secrets.Set(ctx, ws, "TOKEN", value); err != nil {
			t.Fatal(err)
		}
	}
	inA, err := f.images.Resolve(ctx, a, withSecret())
	if err != nil {
		t.Fatal(err)
	}
	inB, err := f.images.Resolve(ctx, b, withSecret())
	if err != nil {
		t.Fatal(err)
	}
	if inA.Image.ID == inB.Image.ID {
		t.Fatal("another workspace's secret of the same name builds another image")
	}
	var dockerfile string
	if err := f.pool.QueryRow(ctx, "select dockerfile from images where id = $1", inA.Image.ID).Scan(&dockerfile); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dockerfile, "--mount=type=secret,id=TOKEN,env=TOKEN,required=true") || strings.Contains(dockerfile, value) {
		t.Fatalf("the step mounts the secret and the Dockerfile never holds its value:\n%s", dockerfile)
	}
	if _, err := f.secrets.Set(ctx, a, "TOKEN", "rotated"); err != nil {
		t.Fatal(err)
	}
	rotated, err := f.images.Build(ctx, a, withSecret(), false)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Image.ID == inA.Image.ID || rotated.Build == nil {
		t.Fatalf("a new secret version builds a new image: %+v", rotated)
	}
	versionsArg := func(id string) string {
		t.Helper()
		var d string
		if err := f.pool.QueryRow(ctx, "select dockerfile from images where id = $1", id).Scan(&d); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(d, "\n") {
			if strings.HasPrefix(line, "ARG LAZYCLOUD_BUILD_SECRET_VERSIONS=") {
				return line
			}
		}
		t.Fatalf("no secret versions argument in:\n%s", d)
		return ""
	}
	if versionsArg(inA.Image.ID) == versionsArg(rotated.Image.ID) {
		t.Fatal("the secret versions argument follows the secret's version")
	}

	host := f.host(t)
	if _, err := scheduling.NewScheduling(f.pool, f.execution, slog.New(slog.DiscardHandler)).Place(ctx); err != nil {
		t.Fatal(err)
	}
	starts, err := f.execution.BuildStarts(ctx, host)
	if err != nil || len(starts) != 1 {
		t.Fatalf("want one build start, got %v %v", starts, err)
	}
	command, err := f.images.BuildCommandOf(ctx, host, starts[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(command.Secrets) != 1 || command.Secrets["TOKEN"] != "rotated" || command.GPUs != 0 {
		t.Fatalf("the build command carries the current secret value and no GPU: %+v", command)
	}
	if err := f.secrets.Delete(ctx, a, "TOKEN"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.images.BuildCommandOf(ctx, host, starts[0]); !errors.Is(err, images.ErrStaleBuild) {
		t.Fatalf("a build whose secret is gone does not start: %v", err)
	}
	build, err := f.images.GetBuild(ctx, f.listener, a, rotated.Build.ID, 0)
	if err != nil || build.Status != images.BuildFailed || !strings.Contains(build.Failure, "secret TOKEN was deleted") {
		t.Fatalf("it fails naming the secret: %+v %v", build, err)
	}
}

func TestGPUBuildsAreAdmittedAndPlacedByTheirModel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.copyBuildImages(t)
	ctx := t.Context()
	ws := f.workspace(t, "a")
	build := func(model billing.GPUType, command string) (images.Resolution, error) {
		def := numpy()
		def.Gpu, def.Commands = new(string(model)), &[]string{command}
		return f.images.Build(ctx, ws, def, false)
	}
	var offered []billing.GPUType
	for _, model := range billing.GPUModels() {
		if model.Enabled {
			offered = append(offered, model.Type)
		} else if _, err := build(model.Type, "true"); apitypes.CodeOf(err) != apitypes.Unsupported {
			t.Fatalf("a build on %s, which the platform does not offer: %v", model.Type, err)
		}
	}
	if len(offered) < 2 {
		t.Skip("the platform offers fewer than two GPU models")
	}
	first, err := build(offered[0], "true")
	if err != nil {
		t.Fatal(err)
	}
	if second, err := build(offered[1], "true"); err != nil || second.Image.ID == first.Image.ID {
		t.Fatalf("the GPU model is part of the image identity: %v", err)
	}

	host := compute.HostID(dbtest.One[uuid.UUID](t, f.pool, `
insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, gpu_type, gpu_count, last_seen_at)
values ('g', sha256(gen_random_uuid()::text::bytea), 'online', 8000, 1::bigint << 34, $1, 8, now() + interval '1 hour') returning id`, offered[0]))
	plain := f.host(t)
	if _, err := scheduling.NewScheduling(f.pool, f.execution, slog.New(slog.DiscardHandler)).Place(ctx); err != nil {
		t.Fatal(err)
	}
	if starts, err := f.execution.BuildStarts(ctx, plain); err != nil || len(starts) != 0 {
		t.Fatalf("a GPU build is placed on a host without GPUs: %v %v", starts, err)
	}
	starts, err := f.execution.BuildStarts(ctx, host)
	if err != nil || len(starts) != 1 || starts[0].Build != first.Build.ID {
		t.Fatalf("the %s host gets only the %s build: %v %v", offered[0], offered[0], starts, err)
	}
	if command, err := f.images.BuildCommandOf(ctx, host, starts[0]); err != nil || command.GPUs != 1 {
		t.Fatalf("the build holds one GPU: %+v %v", command, err)
	}
	container := uuid.UUID(starts[0].Container)
	if !dbtest.One[bool](t, f.pool, "select gpu_type = $2 and gpu_count = 1 from containers where id = $1", container, offered[0]) {
		t.Fatal("the build's container does not record the GPU it is billed for")
	}

	dbtest.Exec(t, f.pool, "update containers set gpu_count = 1000 where id = $1", container)
	if _, err := build(offered[0], "echo second"); apitypes.CodeOf(err) != apitypes.LimitReached {
		t.Fatalf("a build past the account's GPUs: %v", err)
	}
}
