package images_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func (f fixture) replica(t *testing.T) *images.Images {
	return newImages(t, f.pool, f.execution, f.secrets, f.storage, images.Config{
		PlatformTransferBackoff: images.PlatformTransferBackoff,
		Registry:                f.registry, Repository: "lazycloud", Insecure: true, ManagedBase: f.registry + "/library/python:{version}-slim",
	})
}

func TestPlatformImagesConvertOnceAcrossReplicas(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	host := f.host(t)
	img, err := random.Image(4096, 2)
	if err != nil {
		t.Fatal(err)
	}
	digest := pushImage(t, f.registry+"/tools/builder:1", img)
	reference := f.registry + "/tools/builder:1@" + digest

	if _, err := f.pool.Exec(ctx, `insert into platform_images (reference, architecture, lease_token, leased_until)
		values ($1, 'amd64', gen_random_uuid(), now() + interval '1 hour')`, reference); err != nil {
		t.Fatal(err)
	}
	if err := f.images.ConvertPlatformImage(ctx, reference, "amd64"); err != nil {
		t.Fatal(err)
	}
	pulls, err := f.images.PlatformPulls(ctx, host, []string{reference})
	if err != nil || pulls[0].Pull != nil || pulls[0].Failure != "" || pulls[0].Architecture != "amd64" {
		t.Fatalf("an image another replica converts waits: %+v %v", pulls, err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_layers"); n != 0 {
		t.Fatalf("a held lease converted %d layers", n)
	}

	if _, err := f.pool.Exec(ctx, "update platform_images set leased_until = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	replicas := []*images.Images{f.images, f.replica(t)}
	var wg sync.WaitGroup
	for n := range 6 {
		wg.Go(func() {
			if err := replicas[n%2].ConvertPlatformImage(ctx, reference, "amd64"); err != nil {
				t.Errorf("convert: %v", err)
			}
		})
	}
	wg.Wait()
	mirror := f.registry + "/lazycloud/platform/" + strings.ReplaceAll(f.registry, ":", "-") + "/tools/builder@" + digest
	for _, im := range replicas {
		pulls, err := im.PlatformPulls(ctx, host, []string{reference})
		if err != nil || pulls[0].Pull == nil || pulls[0].Pull.Reference != mirror || pulls[0].Pull.Platform != "linux/amd64" {
			t.Fatalf("a converted platform image pulls its copy %s: %+v %v", mirror, pulls, err)
		}
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_layers where workspace_id is null"); n != 2 {
		t.Fatalf("%d shared pairs, want 2", n)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_layer_uploads"); n != 0 {
		t.Fatalf("%d uploads left: a second conversion ran", n)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from platform_images where lease_token is null and failure is null"); n != 1 {
		t.Fatal("the conversion's lease and failure stayed")
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_reference_uses where reference = $1", mirror); n != 1 {
		t.Fatal("the converted copy is not live for the layer sweep")
	}
	var got []imagefs.Digest
	for _, u := range readsOf(t, f.images, mirror, host).Layers {
		_, ix, err := imagefs.FetchIndex(ctx, http.DefaultClient, u.Index)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ix.Layer)
	}
	if want := diffIDs(t, img); !slices.Equal(got, want) {
		t.Fatalf("the copy's pairs hold %v, want %v", got, want)
	}

	derived := onBase(t, img)
	derivedDigest := pushImage(t, f.registry+"/tools/mount:1", derived)
	if err := f.images.ConvertPlatformImage(ctx, f.registry+"/tools/mount:1@"+derivedDigest, "amd64"); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from image_layers"); n != 3 {
		t.Fatalf("an image on a converted base made %d pairs in all, want 3", n)
	}
}

func TestPlatformImageFailuresAreTypedAndRetried(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	host := f.host(t)
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	if err := tw.WriteHeader(&tar.Header{Name: "b", Typeflag: tar.TypeLink, Linkname: "a", Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, static.NewLayer(layer.Bytes(), types.DockerUncompressedLayer))
	if err != nil {
		t.Fatal(err)
	}
	broken := f.registry + "/tools/broken:1@" + pushImage(t, f.registry+"/tools/broken:1", img)
	failedAt := func(reference string) time.Time {
		var at time.Time
		if err := f.pool.QueryRow(ctx, "select failed_at from platform_images where reference = $1", reference).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}

	var unconvertible *images.ConversionError
	if err := f.images.ConvertPlatformImage(ctx, broken, "amd64"); !errors.As(err, &unconvertible) {
		t.Fatalf("a layer conversion refuses fails the image: %v", err)
	}
	first := failedAt(broken)
	pulls, err := f.images.PlatformPulls(ctx, host, []string{broken})
	if err != nil || pulls[0].Failure == "" || pulls[0].Pull != nil {
		t.Fatalf("requests get the failure: %+v %v", pulls, err)
	}
	if err := f.images.ConvertPlatformImage(ctx, broken, "amd64"); err != nil || !failedAt(broken).Equal(first) {
		t.Fatalf("a failed image converted again within its retry period: %v", err)
	}
	if _, err := f.pool.Exec(ctx, "update platform_images set failed_at = now() - interval '1 day' where reference = $1", broken); err != nil {
		t.Fatal(err)
	}
	if err := f.images.ConvertPlatformImage(ctx, broken, "amd64"); !errors.As(err, &unconvertible) || !failedAt(broken).After(first) {
		t.Fatalf("past its retry period the image is tried again: %v", err)
	}

	dead := newImages(t, f.pool, f.execution, f.secrets, f.storage, images.Config{PlatformTransferBackoff: images.PlatformTransferBackoff, Registry: "127.0.0.1:1", Repository: "lazycloud", Insecure: true})
	unreachable := "127.0.0.1:1/tools/builder@sha256:" + strings.Repeat("e", 64)
	if err := dead.ConvertPlatformImage(ctx, unreachable, "amd64"); errors.As(err, &unconvertible) || !errors.Is(err, images.ErrRegistryUnavailable) {
		t.Fatalf("an unreachable registry is a transient failure: %v", err)
	}
	pulls, err = dead.PlatformPulls(ctx, host, []string{unreachable})
	if err != nil || pulls[0].Failure != "" || pulls[0].Pull != nil {
		t.Fatalf("requests wait through a transient failure: %+v %v", pulls, err)
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from platform_images where reference = $1 and failure_transient and leased_until is null", unreachable); n != 1 {
		t.Fatal("a transient failure is recorded and ends its lease")
	}
	first = failedAt(unreachable)
	if err := dead.ConvertPlatformImage(ctx, unreachable, "amd64"); err != nil || !failedAt(unreachable).Equal(first) {
		t.Fatalf("a transient failure is tried again at once: %v", err)
	}
	if _, err := f.pool.Exec(ctx, "update platform_images set failed_at = now() - interval '1 day' where reference = $1", unreachable); err != nil {
		t.Fatal(err)
	}
	if err := dead.ConvertPlatformImage(ctx, unreachable, "amd64"); err == nil || !failedAt(unreachable).After(first) {
		t.Fatalf("after its delay a transient failure is tried again: %v", err)
	}

	refused := []string{
		"docker.io/library/busybox:latest",
		"10.0.0.1/tools/builder@sha256:" + strings.Repeat("a", 64),
		f.registry + "/lazycloud/images/" + strings.Repeat("b", 64) + "@sha256:" + strings.Repeat("b", 64),
	}
	pulls, err = f.images.PlatformPulls(ctx, host, refused)
	if err != nil {
		t.Fatal(err)
	}
	for n, p := range pulls {
		if p.Failure == "" {
			t.Errorf("%s is refused: %+v", refused[n], p)
		}
		if err := f.images.ConvertPlatformImage(ctx, refused[n], "amd64"); err == nil {
			t.Errorf("%s converts", refused[n])
		}
	}
	if n := dbtest.One[int](t, f.pool, "select count(*) from platform_images where reference = any($1)", refused); n != 0 {
		t.Fatalf("refused references left %d rows", n)
	}

	healthy, err := random.Image(4096, 1)
	if err != nil {
		t.Fatal(err)
	}
	disk := f.registry + "/tools/builder:disk@" + pushImage(t, f.registry+"/tools/builder:disk", healthy)
	tmp := os.Getenv("TMPDIR")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if err := f.images.ConvertPlatformImage(ctx, disk, "amd64"); !errors.Is(err, images.ErrServerDisk) || errors.As(err, &unconvertible) {
		t.Fatalf("an unwritable temporary directory is the server's disk failure: %v", err)
	}
	pulls, err = f.images.PlatformPulls(ctx, host, []string{disk})
	if err != nil || !strings.Contains(pulls[0].Failure, images.ErrServerDisk.Error()) || pulls[0].Pull != nil {
		t.Fatalf("hosts get the disk failure: %+v %v", pulls, err)
	}
	t.Setenv("TMPDIR", tmp)
	if _, err := f.pool.Exec(ctx, "update platform_images set failed_at = now() - interval '1 day' where reference = $1", disk); err != nil {
		t.Fatal(err)
	}
	if err := f.images.ConvertPlatformImage(ctx, disk, "amd64"); err != nil {
		t.Fatal(err)
	}
	if pulls, err := f.images.PlatformPulls(ctx, host, []string{disk}); err != nil || pulls[0].Pull == nil {
		t.Fatalf("a writable directory converts the image: %+v %v", pulls, err)
	}
}

func hangingRegistry(t *testing.T) string {
	t.Helper()
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(func() { close(done); server.Close() })
	return strings.TrimPrefix(server.URL, "http://")
}

func TestPlatformLeasesAreRenewedAndTakenOverFromACrashedOwner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	registry := hangingRegistry(t)
	replica := func() *images.Images {
		return newImages(t, f.pool, f.execution, f.secrets, f.storage, images.Config{PlatformTransferBackoff: images.PlatformTransferBackoff, Registry: registry, Repository: "lazycloud", Insecure: true})
	}
	owner, other := replica(), replica()
	const lease = 3 * time.Second
	reference := registry + "/tools/builder@sha256:" + strings.Repeat("c", 64)
	convert := func(ctx context.Context, im *images.Images) <-chan error {
		ended := make(chan error, 1)
		go func() { ended <- images.ConvertPlatformImageLeased(ctx, im, reference, "amd64", lease) }()
		return ended
	}
	end := func(what string, ended <-chan error) error {
		t.Helper()
		select {
		case err := <-ended:
			return err
		case <-time.After(testkit.WaitLimit):
			t.Fatalf("timed out waiting until %s", what)
			return nil
		}
	}
	held := func() (token string, until time.Time) {
		t.Helper()
		var stored *string
		var leased *time.Time
		err := f.pool.QueryRow(ctx, "select lease_token::text, leased_until from platform_images where reference = $1", reference).Scan(&stored, &leased)
		if errors.Is(err, pgx.ErrNoRows) || stored == nil || leased == nil {
			return "", time.Time{}
		}
		if err != nil {
			t.Fatal(err)
		}
		return *stored, *leased
	}

	owned := convert(ctx, owner)
	testkit.Eventually(t, "the conversion takes its lease", func() bool { token, _ := held(); return token != "" })
	first, firstUntil := held()
	testkit.Eventually(t, "the running conversion renews its lease", func() bool { _, until := held(); return until.After(firstUntil) })
	if token, _ := held(); token != first {
		t.Fatalf("the running conversion's lease passed to %s", token)
	}
	if err := end("a replica leaves a held lease alone", convert(ctx, other)); err != nil {
		t.Fatal(err)
	}

	if _, err := f.pool.Exec(ctx, "update platform_images set lease_token = gen_random_uuid(), leased_until = now() + interval '1 hour' where reference = $1", reference); err != nil {
		t.Fatal(err)
	}
	crashed, _ := held()
	if err := end("the owner that lost its lease stops", owned); err == nil {
		t.Fatal("the owner that lost its lease converted")
	}
	if err := end("a replica leaves a live lease alone", convert(ctx, other)); err != nil {
		t.Fatal(err)
	}
	if token, _ := held(); token != crashed {
		t.Fatalf("a live lease was taken by %s", token)
	}
	if _, err := f.pool.Exec(ctx, "update platform_images set leased_until = now() - interval '1 second' where reference = $1", reference); err != nil {
		t.Fatal(err)
	}
	taking, cancel := context.WithCancel(ctx)
	defer cancel()
	taken := convert(taking, other)
	testkit.Eventually(t, "a replica takes the lapsed lease", func() bool { token, _ := held(); return token != "" && token != crashed })
	cancel()
	if err := end("the replica's conversion ends", taken); err == nil {
		t.Fatal("the replica that took the lapsed lease converted from a registry that never answers")
	}
}

func TestAnImageWithNoBuildForAnArchitectureIsNotConvertedForIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	base, err := random.Image(4096, 1)
	if err != nil {
		t.Fatal(err)
	}
	config, err := base.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	config = config.DeepCopy()
	config.OS, config.Architecture = "linux", "amd64"
	img, err := mutate.ConfigFile(base, config)
	if err != nil {
		t.Fatal(err)
	}
	reference := f.registry + "/tools/single:1@" + pushImage(t, f.registry+"/tools/single:1", img)

	var refused *images.ConversionError
	err = f.images.ConvertPlatformImage(ctx, reference, "arm64")
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "amd64") || !strings.Contains(refused.Reason, "arm64") {
		t.Fatalf("an amd64 image converted for arm64 hosts: %v, want it refused naming both architectures", err)
	}
	if err := f.images.ConvertPlatformImage(ctx, reference, "amd64"); err != nil {
		t.Fatalf("an amd64 image converted for amd64 hosts: %v", err)
	}
}

func TestAnImageIsRefusedOnAHostOfAnotherArchitecture(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	host := f.host(t)
	id := dbtest.One[string](t, f.pool, `
insert into images (digest, id, dockerfile, python_version, architecture)
values (sha256('amd64'), 'img_000000000000000000000001', 'FROM scratch', '3.12', 'amd64') returning id`)
	if err := f.images.CheckRuns(ctx, host, id); err != nil {
		t.Fatalf("an amd64 image on an amd64 host: %v", err)
	}
	dbtest.Exec(t, f.pool, "update hosts set architecture = 'arm64' where id = $1", host)
	var foreign *images.ArchitectureError
	err := f.images.CheckRuns(ctx, host, id)
	if !errors.As(err, &foreign) || !strings.Contains(err.Error(), "amd64") || !strings.Contains(err.Error(), "arm64") {
		t.Fatalf("an amd64 image on an arm64 host: %v, want it refused naming both architectures", err)
	}
}
