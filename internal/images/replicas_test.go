package images_test

import (
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

const replicaRegion = "garage"

func replicated(t *testing.T) storage.Config {
	cfg := storagetest.Config(t)
	cfg.LayerReplicas = map[string]string{replicaRegion: cfg.Bucket}
	return cfg
}

func replicate(t *testing.T, cfg storage.Config, pool *pgxpool.Pool, reference string, positions ...int) {
	t.Helper()
	client := storagetest.Client()
	for _, position := range positions {
		var id uuid.UUID
		if err := pool.QueryRow(t.Context(), "select layer_id from image_reference_layers where reference = $1 and position = $2", reference, position).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, object := range []string{"index", "data"} {
			key := "layers/" + id.String() + "/" + object
			if _, err := client.CopyObject(t.Context(), &s3.CopyObjectInput{
				Bucket: aws.String(cfg.LayerReplicas[replicaRegion]), Key: aws.String(key), CopySource: aws.String(cfg.LayerBucket + "/" + key),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func bucketsOf(t *testing.T, reads images.LayerReads) []string {
	t.Helper()
	var out []string
	for _, l := range reads.Layers {
		for _, raw := range []string{l.Index, l.Data} {
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 2)[0])
		}
	}
	return out
}

func readsOf(t *testing.T, im *images.Images, reference string, host compute.HostID) images.LayerReads {
	t.Helper()
	reads, err := im.LayerReadURLs(t.Context(), []string{reference}, host, time.Minute)
	if err != nil || len(reads) != 1 {
		t.Fatalf("grants of %s: %+v %v", reference, reads, err)
	}
	return reads[reference]
}

func unconverted(t *testing.T, im *images.Images, reference string, host compute.HostID) bool {
	t.Helper()
	reads, err := im.LayerReadURLs(t.Context(), []string{reference}, host, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return len(reads) == 0
}

func TestGrantsReadTheirRegionsCopyOnceConfirmed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := dbtest.New(t)
	cfg := replicated(t)
	store := storage.NewStorage(pool, cfg, compute.NewCompute(pool, nil, compute.Config{}))
	im := newImages(t, pool, execution.NewExecution(pool), secretstest.New(t, pool), store, images.Config{PlatformTransferBackoff: images.PlatformTransferBackoff})
	reference := "registry.test/lazycloud/images/regional@sha256:" + hex64("1")
	convertReference(t, pool, store, reference, [][]byte{[]byte("base layer"), []byte("app layer")})
	regional, elsewhere := hostIn(t, pool, replicaRegion), hostIn(t, pool, "us-west-2")
	main, copied := cfg.LayerBucket, cfg.LayerReplicas[replicaRegion]
	expect := func(host compute.HostID, unconfirmed string, buckets ...string) {
		t.Helper()
		reads := readsOf(t, im, reference, host)
		if got := bucketsOf(t, reads); strings.Join(got, " ") != strings.Join(buckets, " ") || reads.Unconfirmed != unconfirmed {
			t.Fatalf("reads %v, unconfirmed %q; want %v, %q", got, reads.Unconfirmed, buckets, unconfirmed)
		}
	}
	recheck := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, "update image_layer_replicas set checked_at = checked_at - interval '2 minutes'"); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func(want int, pending bool) {
		t.Helper()
		check, err := im.ConfirmReplicas(ctx, reference, replicaRegion, time.Minute)
		if err != nil || check.Checked != want || check.Pending != pending {
			t.Fatalf("checked %+v (%v), want %d checked, pending %v", check, err, want, pending)
		}
	}

	expect(regional, replicaRegion, main, main, main, main)
	expect(elsewhere, "", main, main, main, main)
	if check, err := im.ConfirmReplicas(ctx, reference, "us-west-2", time.Minute); err != nil || check.Checked != 0 {
		t.Fatalf("a region without a copy was checked: %+v %v", check, err)
	}

	confirm(2, true)
	expect(regional, replicaRegion, main, main, main, main)
	replicate(t, cfg, pool, reference, 0)
	confirm(0, true)
	expect(regional, replicaRegion, main, main, main, main)

	recheck()
	confirm(2, true)
	expect(regional, replicaRegion, copied, copied, main, main)
	if ix := readIndex(t, readsOf(t, im, reference, regional).Layers[0].Index); len(ix.Entries) == 0 {
		t.Fatal("the copy's index reads back empty")
	}

	replicate(t, cfg, pool, reference, 1)
	recheck()
	confirm(1, false)
	expect(regional, "", copied, copied, copied, copied)
	recheck()
	confirm(0, false)
	expect(elsewhere, "", main, main, main, main)

	if _, err := pool.Exec(ctx, "update image_layers set unreferenced_since = now() - interval '25 hours'"); err != nil {
		t.Fatal(err)
	}
	if err := im.SweepLayers(ctx, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(ctx, "select count(*) from image_layer_replicas").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d checks outlived their swept layers (%v)", left, err)
	}
}

func TestReplicaChecksRunOncePerLayerAcrossServers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := dbtest.New(t)
	cfg := replicated(t)
	store := storage.NewStorage(pool, cfg, compute.NewCompute(pool, nil, compute.Config{}))
	servers := []*images.Images{
		newImages(t, pool, execution.NewExecution(pool), secretstest.New(t, pool), store, images.Config{PlatformTransferBackoff: images.PlatformTransferBackoff}),
		newImages(t, pool, execution.NewExecution(pool), secretstest.New(t, pool), storage.NewStorage(pool, cfg, compute.NewCompute(pool, nil, compute.Config{})), images.Config{PlatformTransferBackoff: images.PlatformTransferBackoff}),
	}
	reference := "registry.test/lazycloud/images/deduped@sha256:" + hex64("2")
	convertReference(t, pool, store, reference, [][]byte{[]byte("one"), []byte("two"), []byte("three")})
	replicate(t, cfg, pool, reference, 0, 1, 2)

	var mu sync.Mutex
	var wg sync.WaitGroup
	total := 0
	for n := range 8 {
		wg.Go(func() {
			check, err := servers[n%2].ConfirmReplicas(ctx, reference, replicaRegion, time.Minute)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			total += check.Checked
			mu.Unlock()
		})
	}
	wg.Wait()
	if total != 3 {
		t.Fatalf("8 concurrent checks checked %d layers, want 3", total)
	}
	reads := readsOf(t, servers[0], reference, hostIn(t, pool, replicaRegion))
	if reads.Unconfirmed != "" {
		t.Fatalf("a layer is unconfirmed after the checks: %v", bucketsOf(t, reads))
	}
}
