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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// stoppedDisk is an attached disk that holds one file, whose daemon is
// stopped: the daemon holds each request the device is sent and answers none.
type stoppedDisk struct {
	engine   *Engine
	p        diskPaths
	req      AttachRequest
	attached *attachment
	file     string
	kept     []byte
}

func stopDisk(t *testing.T) *stoppedDisk {
	t.Helper()
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	h := newHost(t, 64*frame)
	req := AttachRequest{DiskID: uuid.NewString(), SizeBytes: 1 << 30, Mountpoint: filepath.Join(t.TempDir(), "mnt")}
	h.grant(t, testStore(t), req.DiskID)
	if err := h.engine.Attach(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	p := diskPaths{root: h.engine.root, id: req.DiskID}
	d := &stoppedDisk{engine: h.engine, p: p, req: req, attached: reload(t, p).Attachment,
		file: filepath.Join(req.Mountpoint, "data"), kept: bytes.Repeat([]byte("lazycloud"), 100_000)}
	t.Cleanup(func() { releaseAfterFailure(t, h.engine, p, d.attached) })
	if err := d.rewrite(d.kept, true); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(d.attached.DaemonPID, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	return d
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
func (d *stoppedDisk) rewrite(data []byte, sync bool) error {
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

func (d *stoppedDisk) unwritten() []byte { return bytes.Repeat([]byte("vanishing"), 100_000) }

// rewriteHeld starts a write the stopped daemon holds, and returns what the
// write reports once the kernel answers it.
func (d *stoppedDisk) rewriteHeld(t *testing.T) <-chan error {
	t.Helper()
	wrote := make(chan error, 1)
	go func() { wrote <- d.rewrite(d.unwritten(), true) }()
	testkit.Eventually(t, "the daemon holds a request of the disk", func() bool { return holdsRequest(d.attached.Device) })
	return wrote
}

func holdsRequest(device string) bool {
	inflight, err := os.ReadFile(filepath.Join(sysBlock, deviceName(device), "inflight"))
	return err == nil && strings.Trim(string(inflight), " 0\n") != ""
}

func killDaemon(t *testing.T, p diskPaths, pid int) time.Time {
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
func ends(t *testing.T, what string, done <-chan error, killed time.Time) error {
	t.Helper()
	select {
	case err := <-done:
		t.Logf("%s ended %s after its daemon was gone: %v", what, time.Since(killed).Round(time.Millisecond), err)
		return err
	case <-time.After(testkit.WaitLimit):
		t.Fatalf("%s waits on a request no daemon will answer", what)
		return nil
	}
}

// attachesAgain attaches the disk once more and requires on it what its
// daemon had written and nothing the daemon died holding.
func (d *stoppedDisk) attachesAgain(t *testing.T) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	if err := d.engine.Attach(ctx, d.req); err != nil {
		t.Fatalf("attaching the disk again: %v", err)
	}
	got, err := os.ReadFile(d.file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, d.kept) {
		t.Fatal("the disk attached again does not hold what its daemon had written")
	}
	if err := d.engine.Detach(ctx, d.req.DiskID); err != nil {
		t.Fatalf("detaching the disk attached again: %v", err)
	}
	if device := d.attached.Device; nbdInUse(device) {
		t.Fatalf("%s is still in use", device)
	}
}

func TestDetachReleasesADiskWhoseDaemonDiedHoldingARequest(t *testing.T) {
	d := stopDisk(t)
	wrote := d.rewriteHeld(t)
	killed := killDaemon(t, d.p, d.attached.DaemonPID)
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

func TestDetachFailsWhenTheDisksDaemonDiesWhileItWaits(t *testing.T) {
	for name, held := range map[string]func(*testing.T, *stoppedDisk) (detached, wrote <-chan error){
		"on a request sent before it": func(t *testing.T, d *stoppedDisk) (<-chan error, <-chan error) {
			wrote := d.rewriteHeld(t)
			detached := started(func() error { return d.engine.Detach(context.WithoutCancel(t.Context()), d.req.DiskID) })
			select {
			case err := <-detached:
				t.Fatalf("the detach ended while the disk's daemon, stopped but there, held a request: %v", err)
			case <-time.After(20 * daemonWatch):
			}
			return detached, wrote
		},
		"on its own flush": func(t *testing.T, d *stoppedDisk) (<-chan error, <-chan error) {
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
			d := stopDisk(t)
			detached, wrote := held(t, d)
			killed := killDaemon(t, d.p, d.attached.DaemonPID)
			if err := ends(t, "the detach", detached, killed); err == nil {
				t.Fatal("the detach reported success though the disk's last writes could not reach it")
			}
			if wrote != nil {
				if err := <-wrote; err == nil {
					t.Fatal("a write whose requests the daemon died holding reported success")
				}
			}
			if reload(t, d.p).Attachment == nil {
				t.Fatal("the disk whose last writes could not reach it is no longer recorded attached")
			}
			d.attachesAgain(t)
		})
	}
}

func TestStallingEndsWhenTheDisksDaemonDiesAndItsNextSealReleasesIt(t *testing.T) {
	d := stopDisk(t)
	if err := d.rewrite(d.unwritten(), false); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithoutCancel(t.Context())
	stalled := started(func() error { return d.engine.Stall(ctx, d.req.DiskID, true) })
	testkit.Eventually(t, "the daemon holds a request of the freeze", func() bool { return holdsRequest(d.attached.Device) })
	killed := killDaemon(t, d.p, d.attached.DaemonPID)
	_ = ends(t, "the stall", stalled, killed)
	if err := d.engine.Seal(ctx, d.req.DiskID); !errors.Is(err, ErrAttachmentLost) {
		t.Fatalf("sealing the disk after its daemon died returned %v, want ErrAttachmentLost", err)
	}
	if reload(t, d.p).Attachment != nil {
		t.Fatal("the disk is still attached")
	}
	d.attachesAgain(t)
}

func TestAttachFailsWhenTheDisksDaemonDiesWhileItFormatsAndTheNextAttaches(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithoutCancel(t.Context())
	h := newHost(t, 64*frame)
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
	// The daemon is stopped as soon as the device connects, which is before
	// the disk is formatted.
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
	killed := killDaemon(t, p, connected.DaemonPID)
	if err := ends(t, "the attach", attached, killed); err == nil {
		t.Fatal("the attach reported success though the disk's daemon died while it was formatted")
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
