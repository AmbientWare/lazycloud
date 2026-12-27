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
	first := newHost(t, 64*frame, http.DefaultClient)
	req := AttachRequest{DiskID: diskID, SizeBytes: testDiskBytes, Mountpoint: "/unused"}

	p, state := attachUnmounted(t, first, store, req)
	if first.sealUnmounted(t, p, state) {
		t.Fatal("sealed a head nothing wrote")
	}
	writeExport(t, p, frame+frame/2, frame, 0xa1)
	if dirty, _, err := first.engine.Status(ctx, diskID); err != nil || dirty != 2*frame {
		t.Fatalf("dirty %d after a write across two frames, want both whole frames: %v", dirty, err)
	}
	if !first.sealUnmounted(t, p, state) {
		t.Fatal("did not seal a written head")
	}
	if one := publishOne(t, first.engine, diskID, store, false); one.Generation != 1 || one.AddedBytes <= 0 {
		t.Fatalf("first publish %+v", one)
	}
	if n := frameCount(t, store, diskID); n != 2 {
		t.Fatalf("generation 1 stored %d frames, want 2", n)
	}

	state = reload(t, p)
	writeExport(t, p, 9*frame, 4096, 0xb2)
	if !first.sealUnmounted(t, p, state) {
		t.Fatal("did not seal the second write")
	}
	writing := make(chan error, 1)
	err := first.engine.Publish(ctx, diskID, store, false, func(context.Context, Published) ([]Generation, error) {
		go func() {
			out, err := exec.CommandContext(ctx, "qemu-io", "-f", "raw", "-c", fmt.Sprintf("write -P 0xc3 %d %d", 12*frame, 3*frame), nbdURI(p)).CombinedOutput()
			if err != nil {
				err = fmt.Errorf("%w: %s", err, out)
			}
			writing <- err
		}()
		return nil, nil
	})
	if err != nil {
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

	if !first.sealUnmounted(t, p, state) {
		t.Fatal("did not seal the writes made during the rebase")
	}
	three := publishOne(t, first.engine, diskID, store, false)
	if err := first.engine.Collect(ctx, diskID, store, storeRemover(store)); err != nil {
		t.Fatal(err)
	}
	if n := frameCount(t, store, diskID); n != 4 {
		t.Fatalf("after collecting, generation 3 stores %d frames, want 4", n)
	}

	second := newHost(t, 64*frame, http.DefaultClient)
	other := req
	other.Base = baseOf(three)
	q, _ := attachUnmounted(t, second, store, other)
	requireSameDisk(t, readExport(t, q), want)
}

func TestAPublishAfterOneCutShortHoldsWhatWasSealedSince(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit, "qemu-io")
	store := testStore(t)
	first := newHost(t, 64*frame, http.DefaultClient)
	req := AttachRequest{DiskID: uuid.NewString(), SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	p, state := attachUnmounted(t, first, store, req)
	writeExport(t, p, 0, frame, 0x11)
	first.sealUnmounted(t, p, state)
	left := uploadUnrecorded(t, first.engine, req.DiskID, store)

	state = reload(t, p)
	writeExport(t, p, frame, frame, 0x22)
	first.sealUnmounted(t, p, state)
	want := readExport(t, p)
	recorded := publish(t, first.engine, req.DiskID, store, true)
	if len(recorded) == 0 || recorded[0] != left {
		t.Fatalf("recorded %+v, want the upload left behind %+v first", recorded, left)
	}

	second := newHost(t, 64*frame, http.DefaultClient)
	req.Base = baseOf(recorded[len(recorded)-1])
	q, _ := attachUnmounted(t, second, store, req)
	requireSameDisk(t, readExport(t, q), want)
}

func TestEvictionNeverTouchesUnpublishedWrites(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit, "qemu-io")
	store := testStore(t)
	diskID := uuid.NewString()
	writer := newHost(t, 64*frame, http.DefaultClient)
	req := AttachRequest{DiskID: diskID, SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	p, state := attachUnmounted(t, writer, store, req)
	for i := range int64(16) {
		writeExport(t, p, i*frame, frame, byte(0x10+i))
	}
	writer.sealUnmounted(t, p, state)
	base := publishOne(t, writer.engine, diskID, store, false)
	writer.stop()

	small := newHost(t, 2*frame, http.DefaultClient)
	req.Base = baseOf(base)
	q, qstate := attachUnmounted(t, small, store, req)
	writeExport(t, q, 3*frame, 4096, 0xee)
	want := readExport(t, q)
	for range 2 {
		requireSameDisk(t, readExport(t, q), want)
	}
	if !small.sealUnmounted(t, q, qstate) {
		t.Fatal("the write did not reach the head")
	}
	published := publishOne(t, small.engine, diskID, store, false)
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
	h := newHost(t, 64*frame, http.DefaultClient)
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
	published := publishOne(t, h.engine, diskID, store, true)
	if err := h.engine.Seal(ctx, diskID); err != nil {
		t.Fatal(err)
	}
	if idle := publish(t, h.engine, diskID, store, false); len(idle) > 0 {
		t.Fatalf("publishing an idle disk recorded %+v", idle)
	}
	if err := h.engine.Detach(ctx, diskID); err != nil {
		t.Fatal(err)
	}

	other := newHost(t, 64*frame, http.DefaultClient)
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
	h := newHost(t, 64*frame, http.DefaultClient)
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
	h := newHost(t, 64*frame, http.DefaultClient)
	dir := testkit.ShortDir(t)
	image, root := filepath.Join(dir, "small.img"), filepath.Join(dir, "d")
	run(t, "truncate", "-s", "96M", image)
	run(t, toolMkfs, "-q", image)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	run(t, "mount", "-o", "loop", image, root)
	t.Cleanup(func() { _ = unix.Unmount(root, unix.MNT_DETACH) })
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
		_ = syscall.Kill(daemon, syscall.SIGKILL)
		testkit.Eventually(t, "the killed daemon exits", func() bool { return !daemonMayRun(p, daemon) })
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

const testSilence = 20 * daemonWatch

func eachDeparture(t *testing.T, test func(t *testing.T, silence time.Duration)) {
	t.Helper()
	for name, silence := range map[string]time.Duration{"dies": silenceLimit, "answers nothing": testSilence} {
		t.Run(name, func(t *testing.T) { test(t, silence) })
	}
}

func departed(t *testing.T, what string, engine *Engine, p diskPaths, pid int, done <-chan error) error {
	t.Helper()
	if engine.silence == silenceLimit {
		daemonKilled(t, p, pid)
	}
	err := ends(t, what, done)
	if daemonMayRun(p, pid) {
		t.Fatalf("%s ended and the daemon that answered nothing still runs", what)
	}
	return err
}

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
	h := newHost(t, 64*frame, http.DefaultClient)
	h.engine.silence = silence
	return h.attachDisk(t)
}

func (h *host) attachDisk(t *testing.T) *attachedDisk {
	t.Helper()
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

func releaseAfterFailure(t *testing.T, engine *Engine, p diskPaths, attached ...*attachment) {
	if !t.Failed() {
		return
	}
	if state, err := loadState(p); err == nil && state != nil && state.Attachment != nil {
		attached = append(attached, state.Attachment)
	}
	for _, a := range attached {
		if daemonMayRun(p, a.DaemonPID) {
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

func (d *attachedDisk) rewriteHeld(t *testing.T) <-chan error {
	t.Helper()
	wrote := make(chan error, 1)
	go func() { wrote <- d.rewrite(d.unwritten(), true) }()
	testkit.Eventually(t, "the daemon holds a request of the disk", func() bool { return holdsRequest(d.attached.Device) })
	return wrote
}

func (d *attachedDisk) mountpointOpen(t *testing.T) bool {
	t.Helper()
	mountpoint, err := filepath.EvalSymlinks(d.req.Mountpoint)
	if err != nil {
		t.Fatal(err)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && target == mountpoint {
			return true
		}
	}
	return false
}

func holdsRequest(device string) bool {
	_, waiting := nbdRequests(device)
	return waiting
}

func daemonKilled(t *testing.T, p diskPaths, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the killed daemon exits", func() bool { return !daemonMayRun(p, pid) })
}

func started(op func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- op() }()
	return done
}

func ends(t *testing.T, what string, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(testkit.WaitLimit):
		t.Fatalf("%s waits on a request no daemon will answer", what)
		return nil
	}
}

func (d *attachedDisk) attachesAgain(t *testing.T) {
	t.Helper()
	d.attachesOn(t, d.host)
	released(t, d.attached.Device)
}

func released(t *testing.T, device string) {
	t.Helper()
	testkit.Eventually(t, "the kernel releases "+device+" at its last close, which a udev probe of it may still hold",
		func() bool { return !nbdInUse(device) })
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
	daemonKilled(t, d.p, d.attached.DaemonPID)
	detached := started(func() error { return d.engine.Detach(context.WithoutCancel(t.Context()), d.req.DiskID) })
	if err := ends(t, "the detach", detached); err != nil {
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
			testkit.Eventually(t, "the detach flushes the disk", func() bool {
				select {
				case err := <-detached:
					t.Fatalf("the detach ended while the disk's daemon, stopped but there, held a request: %v", err)
				default:
				}
				return d.mountpointOpen(t)
			})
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
	d.kept = bytes.Repeat([]byte("lazycloud"), 256<<20/9)
	if err := d.rewrite(d.kept, false); err != nil {
		t.Fatal(err)
	}
	d.signal(t, syscall.SIGSTOP)
	detached := started(func() error { return d.engine.Detach(context.WithoutCancel(t.Context()), d.req.DiskID) })
	const rounds = 6
	early := func(err error) {
		t.Helper()
		t.Fatalf("the detach ended before its daemon had answered slowly for %d rounds: %v", rounds, err)
	}
	signal := func(sig syscall.Signal) {
		t.Helper()
		if syscall.Kill(d.attached.DaemonPID, sig) != nil {
			early(ends(t, "the detach", detached))
		}
	}
	deadline := time.Now().Add(testkit.WaitLimit)
	for range rounds {
		answered, _ := nbdRequests(d.attached.Device)
		signal(syscall.SIGCONT)
		for now := answered; now == answered; now, _ = nbdRequests(d.attached.Device) {
			select {
			case err := <-detached:
				early(err)
			default:
			}
			if time.Now().After(deadline) {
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
	if err := ends(t, "the detach", detached); err != nil {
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
		h := newHost(t, 64*frame, http.DefaultClient)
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
		released(t, connected.Device)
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
			err := ends(t, "the seal", started(func() error { return d.engine.Seal(ctx, d.req.DiskID) }))
			if !errors.Is(err, ErrAttachmentLost) {
				t.Fatalf("sealing a disk whose daemon answered nothing returned %v, want ErrAttachmentLost for its silence", err)
			}
			if daemonMayRun(d.p, d.attached.DaemonPID) {
				t.Fatal("the daemon that answered nothing still runs")
			}
			if reload(t, d.p).Attachment != nil {
				t.Fatal("the disk is still attached")
			}
			released(t, d.attached.Device)
			disks, err := d.engine.List(ctx)
			if err != nil || len(disks) != 1 || disks[0].Lost != lostSilent {
				t.Fatalf("the engine lists %+v, %v; want the disk with why its attachment was lost", disks, err)
			}
			d.req.Base = baseOf(publishOne(t, d.engine, d.req.DiskID, d.store, true))
			d.attachesOn(t, newHost(t, 64*frame, http.DefaultClient))
			d.attachesAgain(t)
			if disks, err := d.engine.List(ctx); err != nil || len(disks) != 1 || disks[0].Lost != "" {
				t.Fatalf("after the disk attached again the engine lists %+v, %v; want no loss", disks, err)
			}
		})
	}
}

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
	pass    func()
	read    chan error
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
	first := newHost(t, 64*frame, http.DefaultClient)
	p, state := attachUnmounted(t, first, store, req)
	for i := 1; i <= heldReads; i++ {
		writeExport(t, p, int64(i)*frame, frame, byte(i))
	}
	if !first.sealUnmounted(t, p, state) {
		t.Fatal("did not seal the written head")
	}
	req.Base = baseOf(publishOne(t, first.engine, req.DiskID, store, false))

	b := &heldBase{fetches: &heldFetches{pass: make(chan struct{})}, read: make(chan error, heldReads)}
	b.pass = sync.OnceFunc(func() { close(b.fetches.pass) })
	second := newHost(t, 64*frame, &http.Client{Transport: b.fetches})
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
	if !daemonMayRun(b.p, b.state.Attachment.DaemonPID) || len(b.state.Layers) != layers+1 {
		t.Fatalf("the seal left %d layers of %d and the daemon running: %v", len(b.state.Layers), layers+1, daemonMayRun(b.p, b.state.Attachment.DaemonPID))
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
				err = ends(t, "the stop", stopped)
			}
			if err != nil || daemonMayRun(b.p, pid) {
				t.Fatalf("the stop returned %v with the daemon running %v", err, daemonMayRun(b.p, pid))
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
	err := ends(t, "the seal", b.seal(t))
	if b.fetches.held.Load() == 0 {
		t.Fatal("the seal waited for the killed daemon's reads of the base to end")
	}
	if !errors.Is(err, errSilent) || daemonMayRun(b.p, b.state.Attachment.DaemonPID) {
		t.Fatalf("a seal whose daemon answered nothing ended with the daemon running %v: %v", daemonMayRun(b.p, b.state.Attachment.DaemonPID), err)
	}
	for range heldReads {
		if err := <-b.read; err == nil {
			t.Fatal("a read the killed daemon held reported success")
		}
	}
}

func TestTheKernelSendsADisksDeviceRequestsNoLargerThanAFrame(t *testing.T) {
	d := attachDisk(t, silenceLimit)
	raw, err := os.ReadFile(filepath.Join(sysBlock, deviceName(d.attached.Device), "queue", "max_sectors_kb"))
	if err != nil {
		t.Fatal(err)
	}
	if kb, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err != nil || kb<<10 > frame {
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
	h := newHost(t, 64*frame, http.DefaultClient)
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
	published := publishOne(t, h.engine, diskID, store, false)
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
	h := newHost(t, 64*frame, http.DefaultClient)
	req := AttachRequest{DiskID: diskID, SizeBytes: testDiskBytes, Mountpoint: "/unused"}
	p, state := attachUnmounted(t, h, store, req)
	writeExport(t, p, 2*frame, 3*frame, 0x5a)
	want := readExport(t, p)
	if err := syscall.Kill(state.Attachment.DaemonPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the killed daemon exits", func() bool { return !daemonMayRun(p, state.Attachment.DaemonPID) })

	if err := h.engine.Seal(ctx, diskID); !errors.Is(err, ErrAttachmentLost) {
		t.Fatalf("sealing a disk whose daemon died returned %v, want ErrAttachmentLost", err)
	}
	if err := h.engine.Seal(ctx, diskID); err != nil {
		t.Fatalf("sealing the recovered disk again: %v", err)
	}
	published := publishOne(t, h.engine, diskID, store, false)
	restoredReq := req
	restoredReq.Base = baseOf(published)
	q, _ := attachUnmounted(t, newHost(t, 64*frame, http.DefaultClient), store, restoredReq)
	requireSameDisk(t, readExport(t, q), want)
}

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

func TestSealReleasesADiskWhoseFilesystemFailedAfterAWriteDidNotReachIt(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	h := newHost(t, 64*frame, http.DefaultClient)
	if err := os.MkdirAll(h.engine.root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("tmpfs", h.engine.root, "tmpfs", 0, "size=256m"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Unmount(h.engine.root, unix.MNT_DETACH) })
	d := h.attachDisk(t)
	ctx := context.WithoutCancel(t.Context())
	if err := d.engine.Seal(ctx, d.req.DiskID); err != nil {
		t.Fatal(err)
	}

	filler, err := os.Create(filepath.Join(h.engine.root, "filler"))
	if err != nil {
		t.Fatal(err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(h.engine.root, &st); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fallocate(int(filler.Fd()), 0, 0, int64(st.Bavail)*st.Bsize); err != nil {
		t.Fatal(err)
	}
	if err := d.rewrite(d.unwritten(), true); err == nil {
		t.Fatal("a write the machine had no room for reported success")
	}
	testkit.Eventually(t, "the disk's filesystem stops taking writes", func() bool {
		return errors.Is(os.WriteFile(filepath.Join(d.req.Mountpoint, "probe"), nil, 0o600), unix.EROFS)
	})
	if err := errors.Join(filler.Close(), os.Remove(filler.Name())); err != nil {
		t.Fatal(err)
	}

	if err := d.engine.Seal(ctx, d.req.DiskID); !errors.Is(err, ErrAttachmentLost) {
		t.Fatalf("sealing a disk whose filesystem failed returned %v, want ErrAttachmentLost", err)
	}
	if disks, err := d.engine.List(ctx); err != nil || len(disks) != 1 || disks[0].Attached || disks[0].Lost != lostFilesystem {
		t.Fatalf("the engine lists %+v, %v; want the disk detached and its loss recorded as %q", disks, err, lostFilesystem)
	}
	d.attachesAgain(t)
}

func TestDetachDropsTheGrantOfADiskNeverServed(t *testing.T) {
	h := newHost(t, 64*frame, http.DefaultClient)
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
	h := newHost(t, 64*frame, http.DefaultClient)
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
	first := newHost(t, 64*frame, http.DefaultClient)
	p, state := attachUnmounted(t, first, store, req)
	writeExport(t, p, 0, frame, 0x11)
	first.sealUnmounted(t, p, state)
	base := publishOne(t, first.engine, diskID, store, false)
	state = reload(t, p)
	writeExport(t, p, frame, frame, 0x22)
	first.sealUnmounted(t, p, state)
	lost := uploadUnrecorded(t, first.engine, diskID, store)

	second := newHost(t, 64*frame, http.DefaultClient)
	req.Base = baseOf(base)
	q, qstate := attachUnmounted(t, second, store, req)
	writeExport(t, q, 2*frame, frame, 0x33)
	second.sealUnmounted(t, q, qstate)
	publishOne(t, second.engine, diskID, store, false, *baseOf(lost))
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

type leavingAfterSend struct {
	net.Conn
	command []byte
	leave   context.CancelFunc
}

func (c *leavingAfterSend) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if bytes.Contains(b, c.command) {
		c.leave()
	}
	return n, err
}

func TestASealWhoseCallerLeavesOnceTheDaemonHasTheNewLayerRecordsTheLayerTheDaemonExports(t *testing.T) {
	requireTools(t, toolDaemon, toolImage, toolRunUnit, "qemu-io")
	store := testStore(t)
	first := newHost(t, 64*frame, http.DefaultClient)
	p, state := attachUnmounted(t, first, store, AttachRequest{DiskID: uuid.NewString(), SizeBytes: testDiskBytes, Mountpoint: "/unused"})
	writeExport(t, p, 0, frame, 0xa1)
	client, err := first.engine.served(p, state.Attachment).dialMonitor(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := reconcileHead(t.Context(), p, state, client); err != nil {
		t.Fatal(err)
	}
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	client.conn = &leavingAfterSend{Conn: client.conn, command: []byte(`"transaction"`), leave: leave}
	sealErr := sealFrozen(ctx, p, state, client)
	_ = client.close()

	recorded := reload(t, p)
	if err := first.engine.served(p, recorded.Attachment).monitor(t.Context(), recorded, func(*qmpClient) error { return nil }); err != nil {
		t.Fatalf("after a seal whose caller left (%v) the disk's daemon could not be used: %v", sealErr, err)
	}
}
