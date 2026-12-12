package storage_test

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/billing/billingtest"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	. "github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func countObjects(t *testing.T, bucket, prefix string) int {
	t.Helper()
	n := 0
	pages := s3.NewListObjectsV2Paginator(storagetest.Client(), &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		n += len(page.Contents)
	}
	return n
}

func putObjects(t *testing.T, bucket, prefix string, n int) {
	t.Helper()
	client := storagetest.Client()
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if _, err := client.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String(bucket), Key: aws.String(fmt.Sprintf("%sf%05d", prefix, i)), Body: strings.NewReader("x"),
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestSweepDeletesLargePrefixesInChunks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, volumeSpec)
	f.cfg.DeleteChunk = 10
	f.storage = NewStorage(f.pool, f.cfg, compute.NewCompute(f.pool, nil, compute.Config{}))
	s := f.storage
	volume, err := s.CreateVolume(ctx, f.ws, "data")
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, s, f, "first", []byte("x"))
	bucket := bucketOf(t, f)
	prefix := "volumes/" + volume.Id.String() + "/"
	putObjects(t, bucket, prefix, int(f.cfg.DeleteChunk))
	if err := s.DeleteVolume(ctx, f.ws, "data"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sweep(ctx, slog.Default()); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := f.pool.QueryRow(ctx, `select count(*) from volumes where id = $1`, volume.Id).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("row after one chunk: %d err=%v", rows, err)
	}
	if left := countObjects(t, bucket, prefix); left != 1 {
		t.Fatalf("%d objects after one chunk, want 1", left)
	}
	billingtest.Meter(t, f.pool)
	if _, err := s.Sweep(ctx, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `select count(*) from volumes where id = $1`, volume.Id).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("row after the prefix emptied: %d err=%v", rows, err)
	}
}

func TestSweepKeepsADeletedVolumesRowUntilItsLastUsageIsBilled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, volumeSpec)
	s := f.storage
	volume, err := s.CreateVolume(ctx, f.ws, "data")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVolume(ctx, f.ws, "data"); err != nil {
		t.Fatal(err)
	}
	rows := func() int {
		t.Helper()
		if _, err := s.Sweep(ctx, slog.Default()); err != nil {
			t.Fatal(err)
		}
		return dbtest.One[int](t, f.pool, "select count(*)::int from volumes where id = $1", volume.Id)
	}
	if rows() != 1 {
		t.Fatal("the row went before a metering pass billed the volume to its end")
	}
	billingtest.Meter(t, f.pool)
	if rows() != 0 {
		t.Fatal("the row stayed after the volume's last entry was written")
	}
}

func TestSweepMeasuresPastVolumesItCannotMeasure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, volumeSpec)
	s := f.storage
	volume, err := s.CreateVolume(ctx, f.ws, "data")
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, s, f, "kept.txt", []byte("measured"))
	dbtest.Exec(t, f.pool, "update volumes set size_measured_at = now() - interval '1 hour', size_checked_at = now() - interval '1 hour' where id = $1", volume.Id)
	gone := f.workspace("gone")
	dbtest.Exec(t, f.pool, `
with bucket as (
    insert into workspace_buckets (workspace_id, bucket, region)
    select $1::uuid, 'gone-' || $1::uuid::text, region from workspace_buckets where workspace_id = $2
)
insert into volumes (workspace_id, name) select $1::uuid, 'v' || n from generate_series(1, 15) n`, uuid.UUID(gone), uuid.UUID(f.ws))
	testkit.Eventually(t, "a sweep measures the volume past the ones it cannot measure", func() bool {
		if _, err := s.Sweep(ctx, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		var measured bool
		if err := f.pool.QueryRow(ctx, "select size_measured_at > now() - interval '1 minute' from volumes where id = $1", volume.Id).Scan(&measured); err != nil {
			t.Fatal(err)
		}
		return measured
	})
	if size := dbtest.One[int64](t, f.pool, "select size_bytes from volumes where id = $1", volume.Id); size != int64(len("measured")) {
		t.Fatalf("the volume measured %d bytes, want %d", size, len("measured"))
	}
}

func TestSweepRemovesObjectsWithoutOwners(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, volumeSpec)
	s := f.storage
	SetOrphanAge(s, 0)
	if _, err := s.CreateVolume(ctx, f.ws, "data"); err != nil {
		t.Fatal(err)
	}
	putFile(t, s, f, "kept.txt", []byte("x"))
	bucket := bucketOf(t, f)
	orphanVolume := "volumes/" + uuid.NewString() + "/"
	orphanDisk := "disks/" + uuid.NewString() + "/"
	putObjects(t, bucket, orphanVolume, 3)
	putObjects(t, bucket, orphanDisk, 2)
	orphanArtifact := fmt.Sprintf("workspaces/%s/artifacts/%s", f.ws, uuid.NewString())
	if _, err := storagetest.Client().PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(f.bucket), Key: aws.String(orphanArtifact), Body: strings.NewReader("x"),
	}); err != nil {
		t.Fatal(err)
	}

	result, err := s.Sweep(ctx, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if result.Orphans != 3 {
		t.Fatalf("orphans removed: %d, want two prefixes and one artifact", result.Orphans)
	}
	for _, p := range []string{orphanVolume, orphanDisk} {
		if n := countObjects(t, bucket, p); n != 0 {
			t.Fatalf("%s holds %d objects after the sweep", p, n)
		}
	}
	if n := countObjects(t, f.bucket, orphanArtifact); n != 0 {
		t.Fatalf("orphaned artifact remains")
	}
	listing, err := s.ListVolumeFiles(ctx, f.ws, "data", "", "", 10)
	if err != nil || len(listing.Files) != 1 {
		t.Fatalf("owned volume after the sweep: %v err=%v", paths(listing.Files), err)
	}
}
