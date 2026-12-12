package diskengine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
)

const sysBlock = "/sys/block"

func deviceName(device string) string { return filepath.Base(device) }

func nbdConnected(device string) bool {
	_, err := os.Stat(filepath.Join(sysBlock, deviceName(device), "pid"))
	return err == nil
}

func nbdSizeBytes(device string) (int64, error) {
	raw, err := os.ReadFile(filepath.Join(sysBlock, deviceName(device), "size"))
	if err != nil {
		return 0, fmt.Errorf("read size of %s: %w", device, err)
	}
	sectors, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse size of %s: %w", device, err)
	}
	return sectors * 512, nil
}

func nbdDevices() ([]string, error) {
	entries, err := os.ReadDir(sysBlock)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", sysBlock, err)
	}
	type indexed struct {
		name  string
		index int
	}
	var found []indexed
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Name(), "nbd")
		if !ok {
			continue
		}
		index, err := strconv.Atoi(rest)
		if err != nil {
			continue
		}
		found = append(found, indexed{entry.Name(), index})
	}
	slices.SortFunc(found, func(a, b indexed) int { return a.index - b.index })
	names := make([]string, len(found))
	for i, entry := range found {
		names[i] = entry.name
	}
	return names, nil
}

func claimedDevices(root string) (map[string]bool, error) {
	claimed := map[string]bool{}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", root, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !imagefs.DiskID(entry.Name()) {
			continue
		}
		state, err := loadState(diskPaths{root: root, id: entry.Name()})
		if err != nil {
			return nil, err
		}
		if state != nil && state.Attachment != nil && state.Attachment.Device != "" {
			claimed[deviceName(state.Attachment.Device)] = true
		}
	}
	return claimed, nil
}

// DeviceUse counts the host's nbd devices. A held one is the device of a
// detached disk whose mount another mount namespace copied and still keeps,
// as a sandbox does when its runtime's binary is on the host's root mount;
// no attach takes the device meanwhile.
type DeviceUse struct{ All, Attached, Held int }

// DeviceUse reports how the host's nbd devices are used.
func (e *Engine) DeviceUse() (DeviceUse, error) {
	claimed, err := claimedDevices(e.root)
	if errors.Is(err, os.ErrNotExist) {
		claimed, err = map[string]bool{}, nil
	}
	if err != nil {
		return DeviceUse{}, err
	}
	names, err := nbdDevices()
	if err != nil {
		return DeviceUse{}, err
	}
	use := DeviceUse{All: len(names)}
	for _, name := range names {
		switch {
		case claimed[name]:
			use.Attached++
		case nbdInUse("/dev/" + name):
			use.Held++
		}
	}
	return use, nil
}

// nbdInUse reports whether the kernel still holds a device no attachment
// claims.
func nbdInUse(device string) bool {
	size, err := nbdSizeBytes(device)
	return nbdConnected(device) || err != nil || size != 0
}

func connectNBD(ctx context.Context, p diskPaths, sizeBytes int64, record func(device string) error) error {
	lock, err := lockFile(ctx, p.nbdLockPath())
	if err != nil {
		return err
	}
	defer lock.release()

	claimed, err := claimedDevices(p.root)
	if err != nil {
		return err
	}
	names, err := nbdDevices()
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return fmt.Errorf("no nbd devices under %s; the nbd module was loaded with nbds_max=0", sysBlock)
	}
	held := 0
	for _, name := range names {
		device := "/dev/" + name
		if claimed[name] {
			continue
		}
		if nbdInUse(device) {
			held++
			continue
		}
		if _, err := os.Stat(device); err != nil {
			return fmt.Errorf("%s exists in sysfs but not in /dev; mount the host's /dev: %w", device, err)
		}
		if err := record(device); err != nil {
			return err
		}
		if _, err := runTool(ctx, toolNBDClient, "-unix", p.nbdSocket(), device,
			"-name", exportName, "-block-size", strconv.Itoa(hostproto.DiskBlockBytes)); err != nil {
			return err
		}
		size, err := nbdSizeBytes(device)
		if err != nil {
			return err
		}
		if size != sizeBytes {
			return errors.Join(fmt.Errorf("%s connected with %d bytes, expected %d", device, size, sizeBytes),
				disconnectNBD(context.WithoutCancel(ctx), device))
		}
		return nil
	}
	return fmt.Errorf("device busy: all %d nbd devices are taken, %d of them by detached disks whose mount another mount namespace still holds", len(names), held)
}

// disconnectNBD ends the device's connection and does not wait for the kernel
// to free the device. A mount namespace that copied the disk's mount may keep
// the copy where no process can reach it, and the kernel shows the device as
// connected for as long. connectNBD passes over it.
func disconnectNBD(ctx context.Context, device string) error {
	if !nbdConnected(device) {
		return nil
	}
	_, err := runTool(ctx, toolNBDClient, "-d", device)
	return err
}

func mountsOf(device string) ([]string, error) {
	var stat unix.Stat_t
	if err := unix.Stat(device, &stat); err != nil {
		return nil, fmt.Errorf("stat %s: %w", device, err)
	}
	want := fmt.Sprintf("%d:%d", unix.Major(stat.Rdev), unix.Minor(stat.Rdev))
	mounts, err := hostproto.ReadMounts()
	if err != nil {
		return nil, err
	}
	var points []string
	for _, m := range mounts {
		if m.Device == want {
			points = append(points, m.Path)
		}
	}
	return points, nil
}

// daemonWatch is how often whatever waits on a disk's daemon looks for it.
const daemonWatch = 100 * time.Millisecond

// silenceLimit is how long a disk's daemon may leave what waits on it without
// an answer before it is taken for gone. The slowest request a working daemon
// answers reads two frames of the disk's base, as the kernel sends the device
// requests smaller than a frame, and the snapshotter answers or fails the
// read of a frame within ReadLimit. A monitor command that changes the
// daemon's nodes first waits for the requests the daemon holds, so the
// monitor is given no less.
const silenceLimit = 2*layersource.ReadLimit + layersource.ReadLimit/4

var errSilent = errors.New("answered nothing")

// nbdRequests reads the device's own counts: the requests answered so far,
// whatever the answer, and whether any waits for one. A device whose counts
// cannot be read is taken to have none waiting.
func nbdRequests(device string) (answered uint64, waiting bool) {
	raw, err := os.ReadFile(filepath.Join(sysBlock, deviceName(device), "stat"))
	fields := strings.Fields(string(raw))
	if err != nil || len(fields) < 16 {
		return 0, false
	}
	count := func(field int) uint64 {
		n, _ := strconv.ParseUint(fields[field-1], 10, 64)
		return n
	}
	// The kernel's block/stat.rst numbers the fields: reads, writes, discards
	// and flushes completed are 1, 5, 12 and 16, and requests in flight 9.
	return count(1) + count(5) + count(12) + count(16), count(9) > 0
}

// daemonRead is how many bytes the daemon has read of its files, which grows
// as it answers what it holds, its device's requests or, once it quits and
// its device is no longer answered, the reads of the base it drains.
func daemonRead(pid int) uint64 {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", pid))
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(raw)) {
		if value, ok := strings.CutPrefix(line, "rchar: "); ok {
			n, _ := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			return n
		}
	}
	return 0
}

// progress is how far the daemon has got answering what it holds, and
// whether its device waits on it.
func (d served) progress() (answered uint64, waiting bool) {
	answered, waiting = nbdRequests(d.a.Device)
	return answered + daemonRead(d.a.DaemonPID), waiting
}

// served is an attachment as its daemon serves it. Whatever waits on the
// daemon, an operation on its device or an exchange with its monitor, runs
// through await.
type served struct {
	p       diskPaths
	a       *attachment
	silence time.Duration
	log     *slog.Logger
}

func (e *Engine) served(p diskPaths, a *attachment) served {
	return served{p: p, a: a, silence: e.silence, log: e.log}
}

// wait runs op, which waits on the device.
func (d served) wait(ctx context.Context, op func() error) error {
	return d.await(ctx, false, func(context.Context) error { return op() })
}

// ask runs one exchange with the daemon: a connection to its monitor, a
// command and its answer, or the wait for it to exit. The exchange ends when
// its context does.
func (d served) ask(ctx context.Context, exchange func(context.Context) error) error {
	return d.await(ctx, true, exchange)
}

// await runs op, which waits on the disk's daemon: on requests of the
// device, or with asked set on the daemon itself. Neither ends with the
// daemon. The kernel answers a request the daemon holds only once the device
// is disconnected, and a killed daemon keeps its sockets open for as long as
// a thread of it waits on a read of the base. So as soon as the daemon is
// seen gone, whether it went before op or during it, the device is
// disconnected and op's context ends, and await returns the error that
// brings.
//
// A daemon is silent when something waits on it, a request of the device,
// the monitor's answer or its exit, and for the silence limit it has answered
// neither the monitor nor any request of the device, nor read anything. A
// silent daemon is killed, so that it is gone and writes nothing more to the
// disk, why is kept beside it for whoever finds it gone, and await fails
// with errSilent whatever op returns.
func (d served) await(ctx context.Context, asked bool, op func(context.Context) error) error {
	opCtx, gone := context.WithCancel(ctx)
	defer gone()
	done := make(chan error, 1)
	go func() { done <- op(opCtx) }()
	watch := time.NewTicker(daemonWatch)
	defer watch.Stop()
	var silent error
	answered, since := uint64(0), time.Now()
	for {
		if !daemonAlive(d.p, d.a.DaemonPID) {
			gone()
			if err := disconnectNBD(context.WithoutCancel(ctx), d.a.Device); err != nil {
				return errors.Join(silent, err)
			}
			err := <-done
			if silent != nil {
				return silent
			}
			return err
		}
		if count, waiting := d.progress(); !asked && !waiting || count != answered {
			answered, since = count, time.Now()
		} else if silent == nil && time.Since(since) > d.silence {
			silent = d.killSilent()
		}
		select {
		case err := <-done:
			if silent != nil {
				return silent
			}
			return err
		case <-watch.C:
		}
	}
}

// killSilent kills the daemon for answering nothing when its command line
// shows it to be this disk's daemon, and then returns why.
func (d served) killSilent() error {
	pid := d.a.DaemonPID
	if args, err := processArgs(pid); err != nil || !isDaemon(d.p, args) {
		return nil //nolint:nilerr // Only a process shown to be the daemon is killed.
	}
	silent := fmt.Errorf("qemu-storage-daemon %d %w for %s and was killed", pid, errSilent, d.silence)
	if err := os.WriteFile(d.p.silencedFile(), []byte(silent.Error()), 0o600); err != nil {
		d.log.Error("recording why a disk's daemon is killed failed", "disk_id", d.p.id, "error", err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		d.log.Error("killing a disk's daemon that answered nothing failed", "disk_id", d.p.id, "pid", pid, "error", err)
		return nil
	}
	d.log.Warn("killed a disk's daemon that answered nothing", "disk_id", d.p.id, "pid", pid, "device", d.a.Device, "silence", d.silence)
	return silent
}

func (d served) format(ctx context.Context) error {
	return d.wait(ctx, func() error {
		// Inode tables and the journal are written now rather than by the
		// kernel's lazy init thread, which would keep the head changing for
		// hours after the disk is first used and seal a layer every cycle.
		_, err := runTool(ctx, toolMkfs, "-q", "-F", "-b", strconv.Itoa(hostproto.DiskBlockBytes),
			"-E", "nodiscard,lazy_itable_init=0,lazy_journal_init=0", d.a.Device)
		return err
	})
}

func (d served) mount(ctx context.Context) error {
	if err := os.MkdirAll(d.a.Mountpoint, 0o755); err != nil {
		return fmt.Errorf("create mountpoint %s: %w", d.a.Mountpoint, err)
	}
	return d.wait(ctx, func() error {
		// Online discard turns deleted files into zero clusters in the head,
		// so a flattened layer stops carrying data the filesystem has freed.
		if err := unix.Mount(d.a.Device, d.a.Mountpoint, "ext4", unix.MS_NOATIME, "discard"); err != nil {
			return fmt.Errorf("mount %s at %s: %w", d.a.Device, d.a.Mountpoint, err)
		}
		return nil
	})
}

// grow resizes the mounted ext4 filesystem to fill its device. Growing
// online needs no fsck first, which an unmounted resize would.
func (d served) grow(ctx context.Context) error {
	return d.wait(ctx, func() error {
		_, err := runTool(ctx, toolResizeFS, d.a.Device)
		return err
	})
}

func (d served) unmount(ctx context.Context) error {
	return d.wait(ctx, func() error {
		err := unix.Unmount(d.a.Mountpoint, 0)
		switch {
		case err == nil, errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOENT):
			return nil
		case errors.Is(err, unix.EBUSY):
			return fmt.Errorf("device busy: %s is still in use: %w", d.a.Mountpoint, err)
		default:
			return fmt.Errorf("unmount %s: %w", d.a.Mountpoint, err)
		}
	})
}

// FIFREEZE and FITHAW are _IOWR('X', 119, int) and _IOWR('X', 120, int).
const (
	ioctlFreeze = 0xC0045877
	ioctlThaw   = 0xC0045878
)

func (d served) onFilesystem(ctx context.Context, op func(fd int) error) error {
	return d.wait(ctx, func() error {
		fd, err := unix.Open(d.a.Mountpoint, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", d.a.Mountpoint, err)
		}
		defer func() { _ = unix.Close(fd) }()
		return op(fd)
	})
}

func (d served) ioctl(ctx context.Context, request uint) error {
	return d.onFilesystem(ctx, func(fd int) error {
		if err := unix.IoctlSetInt(fd, request, 0); err != nil {
			return fmt.Errorf("ioctl %s: %w", d.a.Mountpoint, err)
		}
		return nil
	})
}

func (d served) sync(ctx context.Context) error {
	return d.onFilesystem(ctx, func(fd int) error {
		if err := unix.Syncfs(fd); err != nil {
			return fmt.Errorf("sync %s: %w", d.a.Mountpoint, err)
		}
		return nil
	})
}

func (d served) freeze(ctx context.Context) error {
	if err := d.ioctl(ctx, ioctlFreeze); err != nil {
		return fmt.Errorf("freeze: %w", err)
	}
	return nil
}

func (d served) thaw(ctx context.Context) error {
	if err := d.ioctl(ctx, ioctlThaw); err != nil {
		return fmt.Errorf("thaw: %w", err)
	}
	return nil
}

// thawIfFrozen releases a freeze an interrupted seal left behind. EINVAL is
// the kernel's answer for a filesystem that is not frozen.
func (d served) thawIfFrozen(ctx context.Context) error {
	err := d.ioctl(ctx, ioctlThaw)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return fmt.Errorf("thaw: %w", err)
}
