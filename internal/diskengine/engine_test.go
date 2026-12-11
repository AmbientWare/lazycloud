//go:build hostruntime

package diskengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const (
	frame         = imagefs.FrameSize
	testDiskBytes = 16 * frame
)

func TestPublishedGenerationRestoresOnAnotherHost(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit, "qemu-io")
	ctx := t.Context()
	store := testStore(t)
	diskID := uuid.NewString()
	first := newHost(t, 64*frame)
	req := AttachRequest{DiskID: diskID, SizeBytes: testDiskBytes, Mountpoint: "/unused"}

	p, state := attachUnmounted(t, first, store, req)
	if sealUnmounted(t, p, state) {
		t.Fatal("sealed a head nothing wrote")
	}
	writeExport(t, p, frame+frame/2, frame, 0xa1)
	if dirty, _, err := first.engine.Status(ctx, diskID); err != nil || dirty != 2*frame {
		t.Fatalf("dirty %d after a write across two frames, want both whole frames: %v", dirty, err)
	}
	if !sealUnmounted(t, p, state) {
		t.Fatal("did not seal a written head")
	}
	one, err := first.engine.Publish(ctx, diskID, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if one == nil || one.Generation != 1 || one.AddedBytes <= 0 {
		t.Fatalf("first publish %+v", one)
	}
	if retried, err := first.engine.Publish(ctx, diskID, store, false); err != nil || *retried != *one {
		t.Fatalf("a retried publish returned %+v, %v; the first %+v", retried, err, one)
	}
	if err := first.engine.CommitPublished(ctx, diskID, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := first.engine.CommitPublished(ctx, diskID, 1, nil); err != nil {
		t.Fatalf("committing the committed generation again: %v", err)
	}
	if err := first.engine.CommitPublished(ctx, diskID, 5, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("committing a generation never uploaded returned %v", err)
	}
	if n := frameCount(t, store, diskID); n != 2 {
		t.Fatalf("generation 1 stored %d frames, want 2", n)
	}

	state = reload(t, p)
	writeExport(t, p, 9*frame, 4096, 0xb2)
	if !sealUnmounted(t, p, state) {
		t.Fatal("did not seal the second write")
	}
	two, err := first.engine.Publish(ctx, diskID, store, false)
	if err != nil {
		t.Fatal(err)
	}
	writing := make(chan error, 1)
	go func() {
		out, err := exec.CommandContext(ctx, "qemu-io", "-f", "raw", "-c", fmt.Sprintf("write -P 0xc3 %d %d", 12*frame, 3*frame), nbdURI(p)).CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
		writing <- err
	}()
	if err := first.engine.CommitPublished(ctx, diskID, two.Generation, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-writing; err != nil {
		t.Fatal(err)
	}
	if n := frameCount(t, store, diskID); n != 3 {
		t.Fatalf("after generation 2 the disk stores %d frames, want 3", n)
	}
	state = reload(t, p)
	want := make([]byte, testDiskBytes)
	copy(want[frame+frame/2:], bytes.Repeat([]byte{0xa1}, frame))
	copy(want[9*frame:], bytes.Repeat([]byte{0xb2}, 4096))
	copy(want[12*frame:], bytes.Repeat([]byte{0xc3}, 3*frame))
	requireSameDisk(t, readExport(t, p), want)

	if !sealUnmounted(t, p, state) {
		t.Fatal("did not seal the writes made during the rebase")
	}
	three := publishAndCommit(t, first.engine, diskID, store, false)
	if err := first.engine.Collect(ctx, diskID, store, storeRemover(store)); err != nil {
		t.Fatal(err)
	}
	if n := frameCount(t, store, diskID); n != 4 {
		t.Fatalf("after collecting, generation 3 stores %d frames, want 4", n)
	}

	second := newHost(t, 64*frame)
	other := req
	other.Base = baseOf(three)
	q, _ := attachUnmounted(t, second, store, other)
	requireSameDisk(t, readExport(t, q), want)
}

func TestEvictionNeverTouchesUnpublishedWrites(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit, "qemu-io")
	store := testStore(t)
	diskID := uuid.NewString()
	writer := newHost(t, 64*frame)
	req := AttachRequest{DiskID: diskID, SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	p, state := attachUnmounted(t, writer, store, req)
	for i := range int64(16) {
		writeExport(t, p, i*frame, frame, byte(0x10+i))
	}
	sealUnmounted(t, p, state)
	base := publishAndCommit(t, writer.engine, diskID, store, false)
	writer.stop()

	small := newHost(t, 2*frame)
	req.Base = baseOf(base)
	q, qstate := attachUnmounted(t, small, store, req)
	writeExport(t, q, 3*frame, 4096, 0xee)
	want := readExport(t, q)
	for range 2 {
		requireSameDisk(t, readExport(t, q), want)
	}
	if !sealUnmounted(t, q, qstate) {
		t.Fatal("the write did not reach the head")
	}
	published := publishAndCommit(t, small.engine, diskID, store, false)
	if published.Generation != 2 {
		t.Fatalf("publish after eviction %+v", published)
	}
	requireSameDisk(t, readExport(t, q), want)
}

func TestAttachMountsAndRestores(t *testing.T) {
	if err := Check(); err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	store := testStore(t)
	diskID := uuid.NewString()
	h := newHost(t, 64*frame)
	mountpoint := filepath.Join(t.TempDir(), "mnt")
	req := AttachRequest{DiskID: diskID, SizeBytes: 1 << 30, Mountpoint: mountpoint}
	h.grant(t, store, diskID)
	t.Cleanup(func() { _ = h.engine.Detach(context.Background(), diskID) })

	if err := h.engine.Attach(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Attach(ctx, req); err != nil {
		t.Fatalf("attaching an attached disk again: %v", err)
	}
	content := bytes.Repeat([]byte("lazycloud"), 1_000_000)
	if err := os.WriteFile(filepath.Join(mountpoint, "data"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Seal(ctx, diskID); err != nil {
		t.Fatal(err)
	}
	published := publishAndCommit(t, h.engine, diskID, store, true)
	if err := h.engine.Seal(ctx, diskID); err != nil {
		t.Fatal(err)
	}
	if idle, err := h.engine.Publish(ctx, diskID, store, false); err != nil || idle != nil {
		t.Fatalf("publishing an idle disk returned %+v, %v", idle, err)
	}
	if err := h.engine.Detach(ctx, diskID); err != nil {
		t.Fatal(err)
	}

	other := newHost(t, 64*frame)
	other.grant(t, store, diskID)
	t.Cleanup(func() { _ = other.engine.Detach(context.Background(), diskID) })
	req.Base, req.SizeBytes = baseOf(published), 2<<30
	if err := other.engine.Attach(ctx, req); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(mountpoint, "data"))
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(content) {
		t.Fatal("the restored file differs from the one written")
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(mountpoint, &fs); err != nil || int64(fs.Blocks)*fs.Bsize < 1<<30 {
		t.Fatalf("the filesystem did not grow with the disk: %+v %v", fs, err)
	}
	if err := other.engine.Detach(ctx, diskID); err != nil {
		t.Fatal(err)
	}
}

func TestDetachReleasesADiskAnotherMountNamespaceStillHolds(t *testing.T) {
	if err := Check(); err != nil {
		t.Skip(err)
	}
	requireTools(t, "unshare")
	ctx := t.Context()
	store := testStore(t)
	diskID := uuid.NewString()
	h := newHost(t, 64*frame)
	mountpoint := filepath.Join(t.TempDir(), "mnt")
	req := AttachRequest{DiskID: diskID, SizeBytes: 1 << 30, Mountpoint: mountpoint}
	h.grant(t, store, diskID)
	t.Cleanup(func() { _ = h.engine.Detach(context.Background(), diskID) })
	if err := h.engine.Attach(ctx, req); err != nil {
		t.Fatal(err)
	}
	// A sandbox started while the disk is mounted holds a copy of the mount
	// the host cannot unmount, as this namespace does.
	holder := exec.CommandContext(ctx, "unshare", "--mount", "--propagation", "private", "sh", "-c", "echo held; exec sleep 600")
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	})
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "held\n" {
		t.Fatalf("the other mount namespace said %q: %v", line, err)
	}
	content := bytes.Repeat([]byte("lazycloud"), 1_000_000)
	if err := os.WriteFile(filepath.Join(mountpoint, "data"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Detach(ctx, diskID); err != nil {
		t.Fatalf("detaching a disk another mount namespace still holds: %v", err)
	}

	h.grant(t, store, diskID)
	if err := h.engine.Attach(ctx, req); err != nil {
		t.Fatalf("attaching the disk again while its old device is held: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(mountpoint, "data"))
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(content) {
		t.Fatal("the file written before the detach did not reach the disk")
	}
}

func TestSnapshotterDeathLosesTheAttachment(t *testing.T) {
	if err := Check(); err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	store := testStore(t)
	diskID := uuid.NewString()
	h := newHost(t, 64*frame)
	mountpoint := filepath.Join(t.TempDir(), "mnt")
	req := AttachRequest{DiskID: diskID, SizeBytes: 1 << 30, Mountpoint: mountpoint}
	h.grant(t, store, diskID)
	if err := h.engine.Attach(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountpoint, "data"), []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Seal(ctx, diskID); err != nil {
		t.Fatal(err)
	}
	published := publishAndCommit(t, h.engine, diskID, store, false)
	if err := h.engine.Detach(ctx, diskID); err != nil {
		t.Fatal(err)
	}

	req.Base = baseOf(published)
	h.grant(t, store, diskID)
	if err := h.engine.Attach(ctx, req); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.engine.Detach(context.Background(), diskID) })
	if _, _, err := h.engine.Status(t.Context(), diskID); err != nil {
		t.Fatalf("a served disk's status: %v", err)
	}
	h.stop()
	_, _, err := h.engine.Status(t.Context(), diskID)
	if !errors.Is(err, ErrAttachmentLost) {
		t.Fatalf("status after the snapshotter stopped: %v, want ErrAttachmentLost", err)
	}
}

func TestSealRecoversALostDaemon(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit, "qemu-io")
	ctx := t.Context()
	store := testStore(t)
	diskID := uuid.NewString()
	h := newHost(t, 64*frame)
	req := AttachRequest{DiskID: diskID, SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	p, state := attachUnmounted(t, h, store, req)
	writeExport(t, p, 2*frame, 3*frame, 0x5a)
	want := readExport(t, p)
	if err := syscall.Kill(state.Attachment.DaemonPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the killed daemon exits", func() bool { return !daemonAlive(p, state.Attachment.DaemonPID) })

	if err := h.engine.Seal(ctx, diskID); !errors.Is(err, ErrAttachmentLost) {
		t.Fatalf("sealing a disk whose daemon died returned %v, want ErrAttachmentLost", err)
	}
	if err := h.engine.Seal(ctx, diskID); err != nil {
		t.Fatalf("sealing the recovered disk again: %v", err)
	}
	published := publishAndCommit(t, h.engine, diskID, store, false)
	restoredReq := req
	restoredReq.Base = baseOf(published)
	q, _ := attachUnmounted(t, newHost(t, 64*frame), store, restoredReq)
	requireSameDisk(t, readExport(t, q), want)
}

func TestDetachDropsTheGrantOfADiskNeverServed(t *testing.T) {
	h := newHost(t, 64*frame)
	diskID := uuid.NewString()
	h.grant(t, testStore(t), diskID)
	never := Generation{Generation: 1, IndexSHA256: strings.Repeat("0", 64)}
	index := filepath.Join(t.TempDir(), "index")
	if _, err := h.engine.serveBase(t.Context(), diskID, never, index, ""); status.Code(err) == codes.FailedPrecondition {
		t.Fatalf("a granted disk is refused: %v", err)
	}
	if err := h.engine.Detach(t.Context(), diskID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.serveBase(t.Context(), diskID, never, index, ""); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("after the detach the snapshotter answers %v, want FailedPrecondition", err)
	}
}

func TestStalledDiskWritesWaitUntilResumed(t *testing.T) {
	if err := Check(); err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	diskID := uuid.NewString()
	h := newHost(t, 64*frame)
	mountpoint := filepath.Join(t.TempDir(), "mnt")
	h.grant(t, testStore(t), diskID)
	t.Cleanup(func() { _ = h.engine.Detach(context.Background(), diskID) })
	if err := h.engine.Attach(ctx, AttachRequest{DiskID: diskID, SizeBytes: 1 << 30, Mountpoint: mountpoint}); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Stall(ctx, diskID, true); err != nil {
		t.Fatal(err)
	}
	if _, stalled, err := h.engine.Status(t.Context(), diskID); err != nil || !stalled {
		t.Fatalf("a stalled disk's status: stalled %v, %v", stalled, err)
	}
	started, wrote := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		wrote <- os.WriteFile(filepath.Join(mountpoint, "data"), []byte("waited"), 0o600)
	}()
	<-started
	if err := h.engine.Seal(ctx, diskID); err != nil {
		t.Fatalf("sealing a stalled disk: %v", err)
	}
	select {
	case err := <-wrote:
		t.Fatalf("a write to a stalled disk finished: %v", err)
	default:
	}
	if err := h.engine.Stall(ctx, diskID, false); err != nil {
		t.Fatal(err)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
}

func TestHolderCollectsASupersededUpload(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit, "qemu-io")
	ctx := t.Context()
	store := testStore(t)
	diskID := uuid.NewString()
	req := AttachRequest{DiskID: diskID, SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	first := newHost(t, 64*frame)
	p, state := attachUnmounted(t, first, store, req)
	writeExport(t, p, 0, frame, 0x11)
	sealUnmounted(t, p, state)
	base := publishAndCommit(t, first.engine, diskID, store, false)
	state = reload(t, p)
	writeExport(t, p, frame, frame, 0x22)
	sealUnmounted(t, p, state)
	lost, err := first.engine.Publish(ctx, diskID, store, false)
	if err != nil {
		t.Fatal(err)
	}

	second := newHost(t, 64*frame)
	req.Base = baseOf(base)
	q, qstate := attachUnmounted(t, second, store, req)
	writeExport(t, q, 2*frame, frame, 0x33)
	sealUnmounted(t, q, qstate)
	own, err := second.engine.Publish(ctx, diskID, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.engine.CommitPublished(ctx, diskID, own.Generation, []Generation{*baseOf(lost)}); err != nil {
		t.Fatal(err)
	}
	if err := second.engine.Collect(ctx, diskID, store, storeRemover(store)); err != nil {
		t.Fatal(err)
	}
	if n := frameCount(t, store, diskID); n != 2 {
		t.Fatalf("after collecting the lost upload the disk stores %d frames, want the holder's 2", n)
	}
	lostIndex := hostproto.DiskIndexKey(diskID, lost.Generation, lost.IndexSHA256)
	if _, err := storagetest.Client().HeadObject(ctx, &s3.HeadObjectInput{Bucket: &store.Bucket, Key: &lostIndex}); err == nil {
		t.Fatal("the lost upload's index outlived its collection")
	}
}
