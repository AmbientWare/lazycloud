package diskengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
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

func connectNBD(ctx context.Context, p diskPaths, sizeBytes int64, record func(device string) error) (string, error) {
	lock, err := lockFile(ctx, p.nbdLockPath())
	if err != nil {
		return "", err
	}
	defer lock.release()

	claimed, err := claimedDevices(p.root)
	if err != nil {
		return "", err
	}
	names, err := nbdDevices()
	if err != nil {
		return "", err
	}
	if len(names) == 0 {
		return "", fmt.Errorf("no nbd devices under %s; the nbd module was loaded with nbds_max=0", sysBlock)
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
			return "", fmt.Errorf("%s exists in sysfs but not in /dev; mount the host's /dev: %w", device, err)
		}
		if err := record(device); err != nil {
			return "", err
		}
		if _, err := runTool(ctx, toolNBDClient, "-unix", p.nbdSocket(), device,
			"-name", exportName, "-block-size", strconv.Itoa(hostproto.DiskBlockBytes)); err != nil {
			return "", err
		}
		size, err := nbdSizeBytes(device)
		if err != nil {
			return "", err
		}
		if size != sizeBytes {
			return "", errors.Join(fmt.Errorf("%s connected with %d bytes, expected %d", device, size, sizeBytes),
				disconnectNBD(context.WithoutCancel(ctx), device))
		}
		return device, nil
	}
	return "", fmt.Errorf("device busy: all %d nbd devices are taken, %d of them by detached disks whose mount another mount namespace still holds", len(names), held)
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

func formatExt4(ctx context.Context, device string) error {
	// Inode tables and the journal are written now rather than by the kernel's
	// lazy init thread, which would keep the head changing for hours after the
	// disk is first used and seal a layer every cycle.
	_, err := runTool(ctx, toolMkfs, "-q", "-F", "-b", strconv.Itoa(hostproto.DiskBlockBytes),
		"-E", "nodiscard,lazy_itable_init=0,lazy_journal_init=0", device)
	return err
}

func mountExt4(device, mountpoint string) error {
	if err := os.MkdirAll(mountpoint, 0o755); err != nil {
		return fmt.Errorf("create mountpoint %s: %w", mountpoint, err)
	}
	// Online discard turns deleted files into zero clusters in the head, so
	// a flattened layer stops carrying data the filesystem has freed.
	if err := unix.Mount(device, mountpoint, "ext4", unix.MS_NOATIME, "discard"); err != nil {
		return fmt.Errorf("mount %s at %s: %w", device, mountpoint, err)
	}
	return nil
}

// growExt4 resizes a mounted ext4 filesystem to fill its device. Growing
// online needs no fsck first, which an unmounted resize would.
func growExt4(ctx context.Context, device string) error {
	_, err := runTool(ctx, toolResizeFS, device)
	return err
}

func unmount(mountpoint string) error {
	err := unix.Unmount(mountpoint, 0)
	switch {
	case err == nil, errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOENT):
		return nil
	case errors.Is(err, unix.EBUSY):
		return fmt.Errorf("device busy: %s is still in use: %w", mountpoint, err)
	default:
		return fmt.Errorf("unmount %s: %w", mountpoint, err)
	}
}

// FIFREEZE and FITHAW are _IOWR('X', 119, int) and _IOWR('X', 120, int).
const (
	ioctlFreeze = 0xC0045877
	ioctlThaw   = 0xC0045878
)

func filesystemIoctl(mountpoint string, request uint) error {
	fd, err := unix.Open(mountpoint, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", mountpoint, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.IoctlSetInt(fd, request, 0); err != nil {
		return fmt.Errorf("ioctl %s: %w", mountpoint, err)
	}
	return nil
}

func syncFilesystem(mountpoint string) error {
	fd, err := unix.Open(mountpoint, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", mountpoint, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Syncfs(fd); err != nil {
		return fmt.Errorf("sync %s: %w", mountpoint, err)
	}
	return nil
}

func freezeFilesystem(mountpoint string) error {
	if err := filesystemIoctl(mountpoint, ioctlFreeze); err != nil {
		return fmt.Errorf("freeze: %w", err)
	}
	return nil
}

func thawFilesystem(mountpoint string) error {
	if err := filesystemIoctl(mountpoint, ioctlThaw); err != nil {
		return fmt.Errorf("thaw: %w", err)
	}
	return nil
}

// thawIfFrozen releases a freeze an interrupted seal left behind. EINVAL is
// the kernel's answer for a filesystem that is not frozen.
func thawIfFrozen(mountpoint string) error {
	err := filesystemIoctl(mountpoint, ioctlThaw)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return fmt.Errorf("thaw: %w", err)
}
