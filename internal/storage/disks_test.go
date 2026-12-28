package storage_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	. "github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

const diskSpec = `{"name":"fn","disks":[{"name":"root","size_bytes":2147483648,"mount_path":"/"}]}`

func generation(n int64) DiskGeneration {
	return DiskGeneration{Generation: n, IndexSHA256: fmt.Sprintf("%064d", n)}
}

// indexKey spells the stored layout, which indexes already in buckets depend on.
func indexKey(disk uuid.UUID, g DiskGeneration) string {
	return fmt.Sprintf("disks/%s/manifests/%012d-%s", disk, g.Generation, g.IndexSHA256)
}

func TestDiskLeaseFencesHolders(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, diskSpec)
	s := f.storage
	first := f.container()

	lease, err := s.AcquireDisk(ctx, f.host, first, "root")
	if err != nil {
		t.Fatal(err)
	}
	if lease.SizeBytes != 2<<30 || lease.Newest != nil || lease.Read.Bucket == "" || lease.Read.AccessKeyID == "" {
		t.Fatalf("first lease: %+v", lease)
	}
	again, err := s.AcquireDisk(ctx, f.host, first, "root")
	if err != nil || string(again.Token) != string(lease.Token) {
		t.Fatalf("reacquire by the holder: err=%v", err)
	}
	if _, err := s.AcquireDisk(ctx, f.host, first, "undeclared"); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("undeclared disk: %v", err)
	}

	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, generation(1), 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, generation(1), 100); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, generation(3), 100); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("skipped generation: %v", err)
	}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, []byte("forged"), generation(2), 100); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("forged token: %v", err)
	}
	byPath := DiskGeneration{Generation: 2, IndexSHA256: "../../volumes/x"}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, byPath, 100); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("an index named by a path: %v", err)
	}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, generation(2), 100); err != nil {
		t.Fatal(err)
	}

	second := f.container()
	if _, err := s.AcquireDisk(ctx, f.host, second, "root"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("second holder while the first runs: %v", err)
	}
	disk, err := s.GetDisk(ctx, f.ws, "root")
	if err != nil || disk.Status != apitypes.Attached || disk.Generation != 2 || disk.StoredBytes != 200 {
		t.Fatalf("attached disk: %+v err=%v", disk, err)
	}
	if err := s.DeleteDisk(ctx, f.ws, "root"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("delete while attached: %v", err)
	}

	f.stop(first, "stopped")
	if disk, _ := s.GetDisk(ctx, f.ws, "root"); disk.Status != apitypes.Saving {
		t.Fatalf("stopped holder: %s, want saving", disk.Status)
	}
	if _, err := s.AcquireDisk(ctx, f.host, second, "root"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("acquire while saving: %v", err)
	}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, generation(3), 100); err != nil {
		t.Fatalf("final publish after stop: %v", err)
	}
	if err := s.ReleaseDisk(ctx, first, lease.Disk, lease.Token, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, generation(4), 100); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("publish after release: %v", err)
	}

	next, err := s.AcquireDisk(ctx, f.host, second, "root")
	if err != nil || string(next.Token) == string(lease.Token) || next.Newest == nil || *next.Newest != generation(3) {
		t.Fatalf("lease after release: %+v err=%v", next, err)
	}
	if err := s.ReleaseDisk(ctx, first, lease.Disk, lease.Token, ""); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("release by a replaced holder: %v", err)
	}

	if _, err := s.RecordDiskGeneration(ctx, f.host, second, next.Disk, next.Token, generation(4), 100); err != nil {
		t.Fatal(err)
	}
	if err := s.CollectDisk(ctx, f.host, second, next.Disk, next.Token, 4, nil, 150); err != nil {
		t.Fatal(err)
	}

	f.stop(second, "host_lost")
	third := f.container()
	last, err := s.AcquireDisk(ctx, f.host, third, "root")
	if err != nil || last.Newest == nil || last.Newest.Generation != 4 {
		t.Fatalf("lease after host loss: %+v err=%v", last, err)
	}
	f.stop(third, "host_lost")
	if err := s.DeleteDisk(ctx, f.ws, "root"); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListDisks(ctx, f.ws, "", 100)
	if err != nil || len(page.Disks) != 0 {
		t.Fatalf("disks after delete: %+v err=%v", page, err)
	}
}

func TestADiskDeletedAsAContainerTakesItIsKept(t *testing.T) {
	t.Parallel()
	f := newFixture(t, diskSpec)
	past := f.container()
	lease, err := f.storage.AcquireDisk(t.Context(), f.host, past, "root")
	if err != nil {
		t.Fatal(err)
	}
	f.stop(past, "stopped")
	if err := f.storage.ReleaseDisk(t.Context(), past, lease.Disk, lease.Token, ""); err != nil {
		t.Fatal(err)
	}
	next := f.container()
	err = dbtest.DecideDuring(t, f.pool, func(tx pgx.Tx) error {
		return New(tx).TakeDiskLease(t.Context(), TakeDiskLeaseParams{ID: lease.Disk, ContainerID: &next, LeaseToken: make([]byte, 32)})
	}, func() error { return f.storage.DeleteDisk(t.Context(), f.ws, "root") })
	if apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("deleting a disk a container just took: %v, want a conflict", err)
	}
}

func TestAReleaseThatLostTheDisksLastWritesSaysSoUntilTheNextLease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, diskSpec)
	s := f.storage
	first := f.container()
	lease, err := s.AcquireDisk(ctx, f.host, first, "root")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordDiskFailure(ctx, first, lease.Disk, lease.Token, &DiskFailure{Operation: apitypes.DiskOperationPublish, Message: "upload refused"}); err != nil {
		t.Fatal(err)
	}
	f.stop(first, "stopped")
	const lost = "disk root stopped being served; what reached it is saved"
	if err := s.ReleaseDisk(ctx, first, lease.Disk, lease.Token, lost); err != nil {
		t.Fatal(err)
	}
	disk, err := s.GetDisk(ctx, f.ws, "root")
	if err != nil || disk.Status != apitypes.Detached || disk.Failure == nil ||
		disk.Failure.Operation != apitypes.DiskOperationRelease || disk.Failure.Message != lost {
		t.Fatalf("disk after a release that lost writes: %s %+v err=%v, want it detached and saying so", disk.Status, disk.Failure, err)
	}

	second := f.container()
	next, err := s.AcquireDisk(ctx, f.host, second, "root")
	if err != nil {
		t.Fatal(err)
	}
	if disk, _ := s.GetDisk(ctx, f.ws, "root"); disk.Failure != nil {
		t.Fatalf("a new holder shows the last release's loss %+v", disk.Failure)
	}
	if err := s.RecordDiskFailure(ctx, second, next.Disk, next.Token, &DiskFailure{Operation: apitypes.DiskOperationRelease, Message: "upload refused"}); err != nil {
		t.Fatal(err)
	}
	f.stop(second, "stopped")
	if err := s.ReleaseDisk(ctx, second, next.Disk, next.Token, ""); err != nil {
		t.Fatal(err)
	}
	if disk, _ := s.GetDisk(ctx, f.ws, "root"); disk.Failure != nil {
		t.Fatalf("a release that lost nothing left the failure %+v", disk.Failure)
	}
}

func TestDiskCollectionIsFencedByTheLease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, diskSpec)
	s := f.storage
	first := f.container()
	lease, err := s.AcquireDisk(ctx, f.host, first, "root")
	if err != nil {
		t.Fatal(err)
	}
	for n := int64(1); n <= 2; n++ {
		if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, generation(n), 100); err != nil {
			t.Fatal(err)
		}
	}
	read, err := s.GrantDiskRead(ctx, f.host, first, lease.Disk, lease.Token)
	if err != nil || read.Bucket != lease.Read.Bucket || read.AccessKeyID == "" {
		t.Fatalf("read grant of the holder: %+v err=%v", read, err)
	}
	prefix := hostproto.DiskPrefix(lease.Disk.String())
	sum := fmt.Sprintf("%064x", 9)
	oldManifest := indexKey(lease.Disk, generation(1))
	chunk := prefix + "frames/" + sum
	other := "disks/" + uuid.NewString() + "/frames/" + sum
	for _, key := range []string{oldManifest, chunk, other} {
		if _, err := storagetest.Client().PutObject(ctx, &s3.PutObjectInput{Bucket: &read.Bucket, Key: aws.String(key), Body: strings.NewReader("x")}); err != nil {
			t.Fatal(err)
		}
	}
	present := func(key string) bool {
		_, err := storagetest.Client().HeadObject(ctx, &s3.HeadObjectInput{Bucket: &read.Bucket, Key: aws.String(key)})
		return err == nil
	}
	for _, keys := range [][]string{{other}, {indexKey(lease.Disk, generation(2))}, {prefix + "../volumes/x"}} {
		if err := s.CollectDisk(ctx, f.host, first, lease.Disk, lease.Token, 2, keys, 1); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Errorf("collecting %v: %v, want Invalid", keys, err)
		}
	}
	if !present(other) {
		t.Fatal("a refused collection deleted another disk's frame")
	}

	if err := s.RecordDiskFailure(ctx, first, lease.Disk, lease.Token, &DiskFailure{Operation: apitypes.DiskOperationRelease, Message: "upload refused"}); err != nil {
		t.Fatal(err)
	}
	f.stop(first, "host_lost")
	second := f.container()
	next, err := s.AcquireDisk(ctx, f.host, second, "root")
	if err != nil {
		t.Fatal(err)
	}
	if disk, _ := s.GetDisk(ctx, f.ws, "root"); disk.Failure != nil {
		t.Fatalf("a new holder shows the old holder's failure %+v", disk.Failure)
	}
	if err := s.CollectDisk(ctx, f.host, first, lease.Disk, lease.Token, 2, []string{oldManifest, chunk}, 1); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("collection by a replaced holder: %v", err)
	}
	if !present(oldManifest) || !present(chunk) {
		t.Fatal("a replaced holder's collection deleted objects")
	}
	if _, err := s.GrantDiskRead(ctx, f.host, first, lease.Disk, lease.Token); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("read grant of a replaced holder: %v", err)
	}
	if err := s.CollectDisk(ctx, f.host, second, next.Disk, next.Token, 2, []string{oldManifest, chunk}, 1); err != nil {
		t.Fatal(err)
	}
	if present(oldManifest) || present(chunk) || !present(other) {
		t.Fatal("the holder's collection did not delete exactly its keys")
	}
	if disk, _ := s.GetDisk(ctx, f.ws, "root"); disk.StoredBytes != 199 {
		t.Fatalf("stored bytes after collecting 1 byte of 200: %d", disk.StoredBytes)
	}

	if err := s.RecordDiskFailure(ctx, second, next.Disk, next.Token, &DiskFailure{Operation: apitypes.DiskOperationPublish, Message: "chunk upload refused"}); err != nil {
		t.Fatal(err)
	}
	disk, err := s.GetDisk(ctx, f.ws, "root")
	if err != nil || disk.Failure == nil || disk.Failure.Operation != apitypes.DiskOperationPublish || disk.Failure.Message != "chunk upload refused" {
		t.Fatalf("disk after a failed publish: %+v err=%v", disk.Failure, err)
	}
	lost := DiskGeneration{Generation: 3, IndexSHA256: fmt.Sprintf("%064x", 0xbad)}
	if _, err := s.RecordDiskGeneration(ctx, f.host, first, lease.Disk, lease.Token, lost, 100); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("an upload after losing the disk: %v", err)
	}
	for range 2 {
		orphans, err := s.RecordDiskGeneration(ctx, f.host, second, next.Disk, next.Token, generation(3), 100)
		if err != nil || !slices.Equal(orphans, []DiskGeneration{lost}) {
			t.Fatalf("the holder's next generation returned orphans %v, %v; want the lost upload", orphans, err)
		}
	}
	if disk, _ := s.GetDisk(ctx, f.ws, "root"); disk.Failure != nil {
		t.Fatalf("a published generation left the failure %+v", disk.Failure)
	}
	if err := s.CollectDisk(ctx, f.host, second, next.Disk, next.Token, 3, []string{indexKey(next.Disk, lost)}, 0); err != nil {
		t.Fatalf("collecting the orphaned index: %v", err)
	}
	if orphans, err := s.RecordDiskGeneration(ctx, f.host, second, next.Disk, next.Token, generation(4), 100); err != nil || len(orphans) != 0 {
		t.Fatalf("a later generation returned orphans %v, %v", orphans, err)
	}
}
