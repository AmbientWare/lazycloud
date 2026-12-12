//go:build hostruntime

package diskengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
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
		t.Fatal(err)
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
	before, err := h.engine.DeviceUse()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Detach(ctx, diskID); err != nil {
		t.Fatalf("detaching a disk another mount namespace still holds: %v", err)
	}
	if use, err := h.engine.DeviceUse(); err != nil || use.Held != before.Held+1 || use.Attached != before.Attached-1 {
		t.Fatalf("after the detach the engine counts %+v, %v; before it %+v, and the disk's device is now held", use, err, before)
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
	_ = holder.Process.Kill()
	_ = holder.Wait()
	testkit.Eventually(t, "the device is free once nothing holds the disk's old mount", func() bool {
		use, err := h.engine.DeviceUse()
		return err == nil && use.Held == before.Held
	})
}

func TestDetachFailsWhileADisksLastWritesCannotReachIt(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store := testStore(t)
	diskID := uuid.NewString()
	h := newHost(t, 64*frame)
	// The engine keeps the disk's writes on a filesystem with little room,
	// so the daemon's writes fail while the daemon, the device and the mount
	// all stay as they are.
	dir := testkit.ShortDir(t)
	image, root := filepath.Join(dir, "small.img"), filepath.Join(dir, "d")
	run(t, "truncate", "-s", "96M", image)
	run(t, toolMkfs, "-q", image)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	run(t, "mount", "-o", "loop", image, root)
	t.Cleanup(func() { _ = unix.Unmount(root, unix.MNT_DETACH) })
	// Room the engine gets back to record the disk's release.
	reserve := filepath.Join(root, "reserve")
	if err := os.WriteFile(reserve, make([]byte, 4<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := New(root, h.bases, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	mountpoint := filepath.Join(t.TempDir(), "mnt")
	h.grant(t, store, diskID)
	if err := engine.Attach(ctx, AttachRequest{DiskID: diskID, SizeBytes: 1 << 30, Mountpoint: mountpoint}); err != nil {
		t.Fatal(err)
	}
	p := diskPaths{root: root, id: diskID}
	attached := reload(t, p).Attachment
	daemon := attached.DaemonPID
	t.Cleanup(func() {
		// Without its daemon the attachment is lost, and a lost one is
		// released whatever it could not write.
		_ = syscall.Kill(daemon, syscall.SIGKILL)
		testkit.Eventually(t, "the killed daemon exits", func() bool { return !daemonAlive(p, daemon) })
		if err := os.Remove(reserve); err != nil {
			t.Error(err)
		}
		if err := engine.Detach(context.Background(), diskID); err != nil {
			t.Errorf("detaching the disk once its attachment is lost: %v", err)
		}
	})
	// The write itself may fail once the filesystem has met the errors.
	_ = os.WriteFile(filepath.Join(mountpoint, "data"), bytes.Repeat([]byte("lazycloud"), 24_000_000), 0o600)
	if err := engine.Detach(ctx, diskID); err == nil {
		t.Fatal("the detach reported success though the disk's last writes could not reach it")
	}
	if reload(t, p).Attachment == nil {
		t.Fatal("the disk whose last writes could not reach it is no longer attached")
	}
}

// testSilence stands in for silenceLimit in a test that waits it out.
const testSilence = 20 * daemonWatch

// eachDeparture runs test for each way a stopped daemon comes to be gone
// while an operation waits on it: the test kills it, or it stays stopped
// until the engine, given the silence limit test passes on to it, does.
func eachDeparture(t *testing.T, test func(t *testing.T, silence time.Duration)) {
	t.Helper()
	for name, silence := range map[string]time.Duration{"dies": silenceLimit, "answers nothing": testSilence} {
		t.Run(name, func(t *testing.T) { test(t, silence) })
	}
}

// departed returns what an operation that waits on a stopped daemon reports
// once the daemon is gone, which it is by then either way.
func departed(t *testing.T, what string, engine *Engine, p diskPaths, pid int, done <-chan error) error {
	t.Helper()
	since := time.Now()
	if engine.silence == silenceLimit {
		since = daemonKilled(t, p, pid)
	}
	err := ends(t, what, done, since)
	if daemonAlive(p, pid) {
		t.Fatalf("%s ended and the daemon that answered nothing still runs", what)
	}
	return err
}

// attachedDisk is an attached disk that holds one file.
type attachedDisk struct {
	host     *host
	store    Store
	engine   *Engine
	p        diskPaths
	req      AttachRequest
	attached *attachment
	file     string
	kept     []byte
}

func attachDisk(t *testing.T, silence time.Duration) *attachedDisk {
	t.Helper()
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	h := newHost(t, 64*frame)
	h.engine.silence = silence
	req := AttachRequest{DiskID: uuid.NewString(), SizeBytes: 1 << 30, Mountpoint: filepath.Join(t.TempDir(), "mnt")}
	store := testStore(t)
	h.grant(t, store, req.DiskID)
	if err := h.engine.Attach(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	p := diskPaths{root: h.engine.root, id: req.DiskID}
	d := &attachedDisk{host: h, store: store, engine: h.engine, p: p, req: req, attached: reload(t, p).Attachment,
		file: filepath.Join(req.Mountpoint, "data"), kept: bytes.Repeat([]byte("lazycloud"), 100_000)}
	t.Cleanup(func() { releaseAfterFailure(t, h.engine, p, d.attached) })
	if err := d.rewrite(d.kept, true); err != nil {
		t.Fatal(err)
	}
	return d
}

// stopDisk attaches a disk and stops its daemon, which then holds each
// request the device is sent and answers none.
func stopDisk(t *testing.T, silence time.Duration) *attachedDisk {
	t.Helper()
	d := attachDisk(t, silence)
	d.signal(t, syscall.SIGSTOP)
	return d
}

func (d *attachedDisk) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(d.attached.DaemonPID, sig); err != nil {
		t.Fatal(err)
	}
}

// releaseAfterFailure releases what a failed test left: an operation that
// waits on a daemon's request ends once the daemon is gone and the device is
// disconnected, and the disk then detaches as a lost one.
func releaseAfterFailure(t *testing.T, engine *Engine, p diskPaths, attached ...*attachment) {
	if !t.Failed() {
		return
	}
	if state, err := loadState(p); err == nil && state != nil && state.Attachment != nil {
		attached = append(attached, state.Attachment)
	}
	for _, a := range attached {
		if daemonAlive(p, a.DaemonPID) {
			_ = syscall.Kill(a.DaemonPID, syscall.SIGKILL)
		}
		if a.Device != "" {
			_ = disconnectNBD(context.Background(), a.Device)
		}
	}
	_ = engine.Detach(context.Background(), p.id)
}

// rewrite replaces the file's contents in place. Unless it syncs it sends the
// device nothing: the file's pages are in memory from the write before.
func (d *attachedDisk) rewrite(data []byte, sync bool) error {
	file, err := os.OpenFile(d.file, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteAt(data, 0)
	if sync {
		err = errors.Join(err, file.Sync())
	}
	return errors.Join(err, file.Close())
}

func (d *attachedDisk) unwritten() []byte { return bytes.Repeat([]byte("vanishing"), 100_000) }

// rewriteHeld starts a write the stopped daemon holds, and returns what the
// write reports once the kernel answers it.
func (d *attachedDisk) rewriteHeld(t *testing.T) <-chan error {
	t.Helper()
	wrote := make(chan error, 1)
	go func() { wrote <- d.rewrite(d.unwritten(), true) }()
	testkit.Eventually(t, "the daemon holds a request of the disk", func() bool { return holdsRequest(d.attached.Device) })
	return wrote
}

func holdsRequest(device string) bool {
	_, waiting := nbdRequests(device)
	return waiting
}

func daemonKilled(t *testing.T, p diskPaths, pid int) time.Time {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the killed daemon exits", func() bool { return !daemonAlive(p, pid) })
	return time.Now()
}

func started(op func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- op() }()
	return done
}

// ends returns what the operation reports, which it must within a limit far
// above the time the engine takes to see a daemon gone.
func ends(t *testing.T, what string, done <-chan error, since time.Time) error {
	t.Helper()
	select {
	case err := <-done:
		t.Logf("%s ended after %s: %v", what, time.Since(since).Round(time.Millisecond), err)
		return err
	case <-time.After(testkit.WaitLimit):
		t.Fatalf("%s waits on a request no daemon will answer", what)
		return nil
	}
}

// attachesAgain attaches the disk once more and requires on it what its
// daemon had written and nothing the daemon died holding.
func (d *attachedDisk) attachesAgain(t *testing.T) {
	t.Helper()
	d.attachesOn(t, d.host)
	if device := d.attached.Device; nbdInUse(device) {
		t.Fatalf("%s is still in use", device)
	}
}

func (d *attachedDisk) attachesOn(t *testing.T, h *host) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h.grant(t, d.store, d.req.DiskID)
	if err := h.engine.Attach(ctx, d.req); err != nil {
		t.Fatalf("attaching the disk again: %v", err)
	}
	got, err := os.ReadFile(d.file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, d.kept) {
		t.Fatal("the disk attached again does not hold what its daemon had written")
	}
	if err := h.engine.Detach(ctx, d.req.DiskID); err != nil {
		t.Fatalf("detaching the disk attached again: %v", err)
	}
}

func TestDetachReleasesADiskWhoseDaemonDiedHoldingARequest(t *testing.T) {
	d := stopDisk(t, silenceLimit)
	wrote := d.rewriteHeld(t)
	killed := daemonKilled(t, d.p, d.attached.DaemonPID)
	detached := started(func() error { return d.engine.Detach(context.WithoutCancel(t.Context()), d.req.DiskID) })
	if err := ends(t, "the detach", detached, killed); err != nil {
		t.Fatalf("detaching a disk whose daemon died holding a request: %v", err)
	}
	if err := <-wrote; err == nil {
		t.Fatal("a write whose requests the daemon died holding reported success")
	}
	if reload(t, d.p).Attachment != nil {
		t.Fatal("the disk is still attached")
	}
	d.attachesAgain(t)
}

func TestDetachFailsWhenTheDisksDaemonDiesOrAnswersNothingWhileItWaits(t *testing.T) {
	for name, held := range map[string]func(*testing.T, *attachedDisk) (detached, wrote <-chan error){
		"on a request sent before it": func(t *testing.T, d *attachedDisk) (<-chan error, <-chan error) {
			wrote := d.rewriteHeld(t)
			detached := started(func() error { return d.engine.Detach(context.WithoutCancel(t.Context()), d.req.DiskID) })
			select {
			case err := <-detached:
				t.Fatalf("the detach ended before the disk's daemon, stopped but there, had held a request for half the silence limit: %v", err)
			case <-time.After(testSilence / 2):
			}
			return detached, wrote
		},
		"on its own flush": func(t *testing.T, d *attachedDisk) (<-chan error, <-chan error) {
			if err := d.rewrite(d.unwritten(), false); err != nil {
				t.Fatal(err)
			}
			if holdsRequest(d.attached.Device) {
				t.Fatal("the daemon holds a request before the detach flushes the disk")
			}
			detached := started(func() error { return d.engine.Detach(context.WithoutCancel(t.Context()), d.req.DiskID) })
			testkit.Eventually(t, "the daemon holds a request of the detach's flush", func() bool { return holdsRequest(d.attached.Device) })
			return detached, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachDeparture(t, func(t *testing.T, silence time.Duration) {
				d := stopDisk(t, silence)
				detached, wrote := held(t, d)
				if err := departed(t, "the detach", d.engine, d.p, d.attached.DaemonPID, detached); err == nil {
					t.Fatal("the detach reported success though the disk's last writes could not reach it")
				}
				if wrote != nil {
					if err := <-wrote; err == nil {
						t.Fatal("a write whose requests the daemon never answered reported success")
					}
				}
				if reload(t, d.p).Attachment == nil {
					t.Fatal("the disk whose last writes could not reach it is no longer recorded attached")
				}
				// The next round's seal releases the lost attachment and
				// records why it went.
				ctx := context.WithoutCancel(t.Context())
				if err := d.engine.Seal(ctx, d.req.DiskID); !errors.Is(err, ErrAttachmentLost) {
					t.Fatalf("sealing the disk after its daemon was gone returned %v, want ErrAttachmentLost", err)
				}
				want := lostDaemon
				if silence != silenceLimit {
					want = lostSilent
				}
				if disks, err := d.engine.List(ctx); err != nil || len(disks) != 1 || disks[0].Lost != want {
					t.Fatalf("the engine lists %+v, %v; want the disk's loss recorded as %q", disks, err, want)
				}
				d.attachesAgain(t)
			})
		})
	}
}

func TestDetachIsNotCutWhileTheDisksDaemonAnswersSlowly(t *testing.T) {
	d := attachDisk(t, testSilence)
	// More unwritten data than the daemon writes in the moments it runs below.
	d.kept = bytes.Repeat([]byte("lazycloud"), 256<<20/9)
	if err := d.rewrite(d.kept, false); err != nil {
		t.Fatal(err)
	}
	d.signal(t, syscall.SIGSTOP)
	began := time.Now()
	detached := started(func() error { return d.engine.Detach(context.WithoutCancel(t.Context()), d.req.DiskID) })
	// The daemon runs until the device has one more answer and then stops
	// for half the silence limit, for several limits on end.
	slow := 3 * testSilence
	early := func(err error) {
		t.Helper()
		t.Fatalf("the detach ended after %s, before its daemon had answered slowly for %s: %v", time.Since(began).Round(time.Millisecond), slow, err)
	}
	// Only the engine ends the daemon.
	signal := func(sig syscall.Signal) {
		t.Helper()
		if syscall.Kill(d.attached.DaemonPID, sig) != nil {
			early(ends(t, "the detach", detached, began))
		}
	}
	for time.Since(began) < slow {
		answered, _ := nbdRequests(d.attached.Device)
		signal(syscall.SIGCONT)
		for now := answered; now == answered; now, _ = nbdRequests(d.attached.Device) {
			select {
			case err := <-detached:
				early(err)
			default:
			}
			if time.Since(began) > testkit.WaitLimit {
				t.Fatal("the daemon answered no request once it ran again")
			}
		}
		signal(syscall.SIGSTOP)
		select {
		case err := <-detached:
			early(err)
		case <-time.After(testSilence / 2):
		}
	}
	signal(syscall.SIGCONT)
	if err := ends(t, "the detach", detached, began); err != nil {
		t.Fatalf("detaching a disk whose daemon answered slowly: %v", err)
	}
	d.attachesAgain(t)
}

func TestStallingEndsWhenTheDisksDaemonDiesOrAnswersNothingAndItsNextSealReleasesIt(t *testing.T) {
	eachDeparture(t, func(t *testing.T, silence time.Duration) {
		d := stopDisk(t, silence)
		if err := d.rewrite(d.unwritten(), false); err != nil {
			t.Fatal(err)
		}
		ctx := context.WithoutCancel(t.Context())
		stalled := started(func() error { return d.engine.Stall(ctx, d.req.DiskID, true) })
		testkit.Eventually(t, "the daemon holds a request of the freeze", func() bool { return holdsRequest(d.attached.Device) })
		_ = departed(t, "the stall", d.engine, d.p, d.attached.DaemonPID, stalled)
		if err := d.engine.Seal(ctx, d.req.DiskID); !errors.Is(err, ErrAttachmentLost) {
			t.Fatalf("sealing the disk after its daemon was gone returned %v, want ErrAttachmentLost", err)
		}
		if reload(t, d.p).Attachment != nil {
			t.Fatal("the disk is still attached")
		}
		d.attachesAgain(t)
	})
}

func TestAttachFailsWhenTheDisksDaemonDiesOrAnswersNothingWhileItFormatsAndTheNextAttaches(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	eachDeparture(t, func(t *testing.T, silence time.Duration) {
		ctx := context.WithoutCancel(t.Context())
		h := newHost(t, 64*frame)
		h.engine.silence = silence
		req := AttachRequest{DiskID: uuid.NewString(), SizeBytes: 8 << 30, Mountpoint: filepath.Join(t.TempDir(), "mnt")}
		h.grant(t, testStore(t), req.DiskID)
		p := diskPaths{root: h.engine.root, id: req.DiskID}
		var connected *attachment
		t.Cleanup(func() {
			if connected != nil {
				releaseAfterFailure(t, h.engine, p, connected)
			}
		})
		attached := started(func() error { return h.engine.Attach(ctx, req) })
		// The daemon is stopped as soon as the device connects, which is
		// before the disk is formatted.
		for connected == nil {
			select {
			case err := <-attached:
				t.Fatalf("the attach ended before its daemon could be stopped: %v", err)
			default:
			}
			if state, err := loadState(p); err == nil && state != nil && state.Attachment != nil && state.Attachment.Device != "" && nbdConnected(state.Attachment.Device) {
				connected = state.Attachment
			}
		}
		if err := syscall.Kill(connected.DaemonPID, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		testkit.Eventually(t, "the daemon holds a request of the attach", func() bool {
			select {
			case err := <-attached:
				t.Fatalf("the attach ended before its daemon held a request: %v", err)
			default:
			}
			return holdsRequest(connected.Device)
		})
		if err := departed(t, "the attach", h.engine, p, connected.DaemonPID, attached); err == nil {
			t.Fatal("the attach reported success though the disk's daemon was gone while it was formatted")
		}
		if reload(t, p).Attachment != nil {
			t.Fatal("the disk whose attach failed is still recorded attached")
		}
		if nbdInUse(connected.Device) {
			t.Fatalf("%s is still in use", connected.Device)
		}
		if err := h.engine.Attach(ctx, req); err != nil {
			t.Fatalf("attaching the disk again: %v", err)
		}
		file := filepath.Join(req.Mountpoint, "data")
		if err := os.WriteFile(file, []byte("formatted"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := h.engine.Detach(ctx, req.DiskID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSealReleasesADiskWhoseDaemonAnswersItsMonitorNothing(t *testing.T) {
	for name, crowd := range map[string]bool{"whose queue is empty": false, "whose queue callers that gave up filled": true} {
		t.Run(name, func(t *testing.T) {
			d := stopDisk(t, testSilence)
			if err := d.rewrite(d.unwritten(), false); err != nil {
				t.Fatal(err)
			}
			if crowd {
				crowdMonitor(t, d.p)
			}
			ctx := context.WithoutCancel(t.Context())
			began := time.Now()
			err := ends(t, "the seal", started(func() error { return d.engine.Seal(ctx, d.req.DiskID) }), began)
			if !errors.Is(err, ErrAttachmentLost) {
				t.Fatalf("sealing a disk whose daemon answered nothing returned %v, want ErrAttachmentLost for its silence", err)
			}
			if waited := time.Since(began); waited < testSilence {
				t.Fatalf("the seal ended after %s, before its daemon had been asked for %s", waited, testSilence)
			}
			if daemonAlive(d.p, d.attached.DaemonPID) {
				t.Fatal("the daemon that answered nothing still runs")
			}
			if reload(t, d.p).Attachment != nil || nbdInUse(d.attached.Device) {
				t.Fatal("the disk is still attached")
			}
			disks, err := d.engine.List(ctx)
			if err != nil || len(disks) != 1 || disks[0].Lost != lostSilent {
				t.Fatalf("the engine lists %+v, %v; want the disk with why its attachment was lost", disks, err)
			}
			// A release publishes what the seal kept and the disk's next
			// holder, here or on another host, attaches that.
			d.req.Base = baseOf(publishAndCommit(t, d.engine, d.req.DiskID, d.store, true))
			d.attachesOn(t, newHost(t, 64*frame))
			d.attachesAgain(t)
			if disks, err := d.engine.List(ctx); err != nil || len(disks) != 1 || disks[0].Lost != "" {
				t.Fatalf("after the disk attached again the engine lists %+v, %v; want no loss", disks, err)
			}
		})
	}
}

// crowdMonitor connects to the stopped daemon's monitor until the daemon's
// listener takes no more, as callers that gave up on it leave it.
func crowdMonitor(t *testing.T, p diskPaths) {
	t.Helper()
	for range 64 {
		var dialer net.Dialer
		conn, err := dialer.DialContext(t.Context(), "unix", p.qmpSocket())
		if errors.Is(err, syscall.EAGAIN) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	t.Fatal("the stopped daemon's monitor took every connection")
}

// A daemon may hold no request of the device when its monitor is asked.
func TestAMonitorThatAnswersNothingIsSilenceThoughTheDeviceWaitsOnNothing(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit)
	h := newHost(t, 64*frame)
	h.engine.silence = testSilence
	req := AttachRequest{DiskID: uuid.NewString(), SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	p, state := attachUnmounted(t, h, testStore(t), req)
	pid := state.Attachment.DaemonPID
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	err := ends(t, "the exchange", started(func() error {
		_, err := h.engine.served(p, state.Attachment).dialMonitor(context.WithoutCancel(t.Context()))
		return err
	}), began)
	if !errors.Is(err, errSilent) || time.Since(began) < testSilence || daemonAlive(p, pid) {
		t.Fatalf("an exchange with a monitor that answered nothing ended after %s with the daemon running %v: %v",
			time.Since(began).Round(time.Millisecond), daemonAlive(p, pid), err)
	}
}

// heldFetches holds each fetch of a disk frame until pass yields, and
// counts the fetches it holds.
type heldFetches struct {
	pass chan struct{}
	held atomic.Int64
}

func (h *heldFetches) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "/frames/") {
		h.held.Add(1)
		defer h.held.Add(-1)
		select {
		case <-h.pass:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// readDirect reads one block of the device past the page cache. It reads at
// the offset without seeking to it: a seek on a block device waits for every
// read of the device in flight, which here is each read the daemon holds.
func readDirect(device string, offset int64) error {
	fd, err := unix.Open(device, unix.O_RDONLY|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", device, err)
	}
	defer func() { _ = unix.Close(fd) }()
	block, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Munmap(block) }()
	if _, err := unix.Pread(fd, block, offset); err != nil {
		return fmt.Errorf("read %s at %d: %w", device, offset, err)
	}
	return nil
}

// heldBase is a disk attached unmounted on a host whose snapshotter fetches
// no frame of the disk's base until one is let through. The daemon holds a
// read of each of the base's frames, and a seal of the disk changes the
// daemon's nodes, which waits for the requests the daemon holds.
type heldBase struct {
	engine  *Engine
	silence time.Duration
	p       diskPaths
	state   *diskState
	device  string
	fetches *heldFetches
	// pass lets every fetch through from then on.
	pass func()
	// read yields what each read the daemon held reports.
	read chan error
}

const heldReads = 8

func holdBase(t *testing.T, silence time.Duration) *heldBase {
	t.Helper()
	requireTools(t, toolDaemon, toolImage, toolRunUnit, toolNBDClient, "qemu-io")
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithoutCancel(t.Context())
	store := testStore(t)
	req := AttachRequest{DiskID: uuid.NewString(), SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	first := newHost(t, 64*frame)
	p, state := attachUnmounted(t, first, store, req)
	for i := 1; i <= heldReads; i++ {
		writeExport(t, p, int64(i)*frame, frame, byte(i))
	}
	if !sealUnmounted(t, p, state) {
		t.Fatal("did not seal the written head")
	}
	req.Base = baseOf(publishAndCommit(t, first.engine, req.DiskID, store, false))

	b := &heldBase{fetches: &heldFetches{pass: make(chan struct{})}, read: make(chan error, heldReads)}
	b.pass = sync.OnceFunc(func() { close(b.fetches.pass) })
	second := newHostFetching(t, 64*frame, &http.Client{Transport: b.fetches})
	t.Cleanup(b.pass)
	second.engine.silence = silence
	b.engine, b.silence = second.engine, silence
	b.p, b.state = attachUnmounted(t, second, store, req)
	if err := connectNBD(ctx, b.p, b.state.SizeBytes, func(device string) error {
		b.state.Attachment.Device = device
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.device = b.state.Attachment.Device
	t.Cleanup(func() { _ = disconnectNBD(context.Background(), b.device) })
	for i := 1; i <= heldReads; i++ {
		go func() { b.read <- readDirect(b.device, int64(i)*frame) }()
	}
	// A probe of the new device may hold a read of its own.
	testkit.Eventually(t, "the daemon holds every read of the base", func() bool {
		stat, _ := os.ReadFile(filepath.Join(sysBlock, deviceName(b.device), "stat"))
		fields := strings.Fields(string(stat))
		if len(fields) < 9 {
			return false
		}
		inFlight, err := strconv.Atoi(fields[8])
		return err == nil && inFlight >= heldReads
	})
	b.state.Stalled, b.state.Head = true, headMayHoldWrites
	return b
}

func (b *heldBase) seal(t *testing.T) <-chan error {
	ctx := context.WithoutCancel(t.Context())
	return started(func() error { return b.engine.seal(ctx, b.p, b.state) })
}

// trickle lets one held read of the base through each half limit, once the
// daemon has answered the one before, until what waits on the daemon ends,
// and returns what it ended with.
func (b *heldBase) trickle(t *testing.T, ended <-chan error) error {
	t.Helper()
	d := b.engine.served(b.p, b.state.Attachment)
	limit := time.After(testkit.WaitLimit)
	after := func(c <-chan time.Time, pass chan<- struct{}) (bool, error) {
		select {
		case err := <-ended:
			return true, err
		case <-limit:
			t.Fatal("what waits on the daemon did not end")
		case pass <- struct{}{}:
		case <-c:
		}
		return false, nil
	}
	for {
		answered, _ := d.progress()
		if done, err := after(nil, b.fetches.pass); done {
			return err
		}
		for now := answered; now == answered; now, _ = d.progress() {
			if done, err := after(time.After(daemonWatch), nil); done {
				return err
			}
		}
		if done, err := after(time.After(b.silence/2), nil); done {
			return err
		}
	}
}

func TestSealIsNotCutWhileSlowReadsOfTheDisksBaseKeepItsMonitorWaiting(t *testing.T) {
	b := holdBase(t, testSilence)
	layers := len(b.state.Layers)
	if err := b.trickle(t, b.seal(t)); err != nil {
		t.Fatalf("a seal whose monitor waited on slow reads of the base: %v", err)
	}
	if !daemonAlive(b.p, b.state.Attachment.DaemonPID) || len(b.state.Layers) != layers+1 {
		t.Fatalf("the seal left %d layers of %d and the daemon running: %v", len(b.state.Layers), layers+1, daemonAlive(b.p, b.state.Attachment.DaemonPID))
	}
	for range heldReads {
		if err := <-b.read; err != nil {
			t.Fatal(err)
		}
	}
}

func (b *heldBase) stop(t *testing.T) <-chan error {
	ctx := context.WithoutCancel(t.Context())
	return started(func() error { return b.engine.served(b.p, b.state.Attachment).stop(ctx) })
}

// A daemon told to quit, by its monitor or by a signal when its monitor
// cannot be reached, first drains the reads of the base it holds. One that
// drains them slowly is waited for as long as it makes progress, here over
// half a minute, and one that makes none is killed.
func TestStopWaitsForADaemonWhileItDrainsAndKillsItWhenItStopsAnswering(t *testing.T) {
	for name, row := range map[string]struct{ drains, signalled bool }{
		"draining slowly":                  {drains: true},
		"draining slowly after a signal":   {drains: true, signalled: true},
		"answering nothing after a signal": {signalled: true},
	} {
		t.Run(name, func(t *testing.T) {
			drains := row.drains
			b := holdBase(t, 5*testSilence)
			pid := b.state.Attachment.DaemonPID
			if row.signalled {
				if err := os.Remove(b.p.qmpSocket()); err != nil {
					t.Fatal(err)
				}
			}
			stopped := b.stop(t)
			var err error
			if drains {
				err = b.trickle(t, stopped)
			} else {
				err = ends(t, "the stop", stopped, time.Now())
			}
			if err != nil || daemonAlive(b.p, pid) {
				t.Fatalf("the stop returned %v with the daemon running %v", err, daemonAlive(b.p, pid))
			}
			if _, err := os.Stat(b.p.silencedFile()); (err == nil) == drains {
				t.Fatalf("a daemon %s was killed for answering nothing: %v", name, err == nil)
			}
		})
	}
}

// A killed daemon keeps its monitor's socket open while a thread of it waits
// on a read of the base, so the seal cannot wait for the monitor to close.
func TestSealEndsOnceItsSilentDaemonIsKilledThoughAReadOfTheBaseStillHoldsTheDaemonsThreads(t *testing.T) {
	b := holdBase(t, testSilence)
	began := time.Now()
	err := ends(t, "the seal", b.seal(t), began)
	if b.fetches.held.Load() == 0 {
		t.Fatal("the seal waited for the killed daemon's reads of the base to end")
	}
	if !errors.Is(err, errSilent) || time.Since(began) < testSilence || daemonAlive(b.p, b.state.Attachment.DaemonPID) {
		t.Fatalf("a seal whose daemon answered nothing ended after %s with the daemon running %v: %v",
			time.Since(began).Round(time.Millisecond), daemonAlive(b.p, b.state.Attachment.DaemonPID), err)
	}
	for range heldReads {
		if err := <-b.read; err == nil {
			t.Fatal("a read the killed daemon held reported success")
		}
	}
}

func TestAnOperationIsNotCutWhileTheDisksDaemonHoldsNoRequest(t *testing.T) {
	d := attachDisk(t, testSilence)
	err := d.engine.served(d.p, d.attached).wait(t.Context(), func() error {
		time.Sleep(2 * testSilence)
		return nil
	})
	if err != nil || !daemonAlive(d.p, d.attached.DaemonPID) {
		t.Fatalf("an operation that took two silence limits on a disk whose daemon held no request was cut: %v", err)
	}
	d.attachesAgain(t)
}

// silenceLimit allows a request two frames of the disk's base.
func TestTheKernelSendsADisksDeviceRequestsSmallerThanAFrame(t *testing.T) {
	d := attachDisk(t, silenceLimit)
	raw, err := os.ReadFile(filepath.Join(sysBlock, deviceName(d.attached.Device), "queue", "max_sectors_kb"))
	if err != nil {
		t.Fatal(err)
	}
	if kb, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err != nil || kb<<10 >= frame {
		t.Fatalf("%s takes requests of %s KiB (%v), and a frame is %d KiB", d.attached.Device, bytes.TrimSpace(raw), err, frame>>10)
	}
	d.attachesAgain(t)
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

// A release deletes the local copy of a disk whose seal reports its
// attachment lost, taking that to mean the head was sealed.
func TestSealReportsALostAttachmentOnlyOnceItReleasedIt(t *testing.T) {
	d := attachDisk(t, silenceLimit)
	ctx := context.WithoutCancel(t.Context())
	busy, err := os.Open(d.file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	daemonKilled(t, d.p, d.attached.DaemonPID)
	if err := d.engine.Seal(ctx, d.req.DiskID); err == nil || errors.Is(err, ErrAttachmentLost) {
		t.Fatalf("sealing a lost disk whose mount is in use returned %v, want a failure that is not ErrAttachmentLost", err)
	}
	if reload(t, d.p).Attachment == nil {
		t.Fatal("the disk whose mount is in use is no longer attached")
	}
	if err := busy.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.engine.Seal(ctx, d.req.DiskID); !errors.Is(err, ErrAttachmentLost) {
		t.Fatalf("sealing the lost disk once its mount was free returned %v, want ErrAttachmentLost", err)
	}
	d.attachesAgain(t)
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
