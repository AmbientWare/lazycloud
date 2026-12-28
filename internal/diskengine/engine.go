// Package diskengine keeps durable disks on a host. A disk is the newest
// generation it published, which the host's snapshotter serves as a
// read-only file whose frames it reads from the workspace bucket on first
// use, under a stack of qcow2 layers in <root>/<disk id>/ holding the
// writes since. A qemu-storage-daemon in a systemd scope of its own, so it
// outlives the call and the process that started it, serves the stack
// through a kernel NBD device mounted as ext4.
//
// Publishing seals the head, reads the frames the sealed layers changed,
// stores those the bucket lacks and writes the next generation's index,
// which names every frame of the disk. The control plane records the
// generation; committing it moves the live stack onto the new generation's
// file and deletes the sealed layers it holds.
//
// Every operation on a disk holds a flock outside the disk's directory, so
// calls from several goroutines or processes serialize per disk. One root
// serves a whole host.
package diskengine

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
)

// Errors callers branch on. Others are wrapped failures.
var (
	// ErrInvalid marks a request the engine refuses without touching the
	// disk: a malformed id, size, generation or store, or a call out of
	// order.
	ErrInvalid = errors.New("invalid disk request")
	// ErrNoLocalState marks a disk this host never attached, as after a
	// failed attach: it holds nothing to publish.
	ErrNoLocalState = errors.New("disk has no local state")
	// ErrAttachmentLost marks an attached disk whose daemon, device, mount
	// or served generation had gone, whose filesystem stopped after a write
	// failed, or whose daemon answered nothing and was killed. Seal releases
	// what remained and seals what had reached the head, so the disk is
	// detached and its writes publish.
	ErrAttachmentLost = errors.New("disk attachment lost")
)

const (
	lostBase       = "the machine's storage service restarted"
	lostChecked    = "the machine could not check the disk"
	lostDevice     = "the disk's connection on the machine closed"
	lostDaemon     = "the machine's disk service stopped"
	lostSilent     = "the machine's disk service stopped responding"
	lostFilesystem = "a write to the disk failed on the machine"
)

// A write to a disk that fails, as when the machine's data volume fills,
// loses what the filesystem had taken, and the kernel stops the filesystem
// until it is unmounted. Some kernels mark it read-only, which statfs
// shows; others keep it writable and fail its flushes with EROFS or EIO,
// which sync marks errFilesystemStopped.
var errFilesystemStopped = errors.New("the disk's filesystem stopped after a write failed")

func filesystemLost(err error) *lostError {
	if !errors.Is(err, errFilesystemStopped) {
		return nil
	}
	return &lostError{lostFilesystem, err}
}

func filesystemReadOnly(a *attachment) *lostError {
	var st unix.Statfs_t
	if err := unix.Statfs(a.Mountpoint, &st); err != nil {
		return &lostError{lostChecked, fmt.Errorf("stat the filesystem at %s: %w", a.Mountpoint, err)}
	}
	if st.Flags&unix.ST_RDONLY == 0 {
		return nil
	}
	return &lostError{lostFilesystem, fmt.Errorf("%w: %s turned read-only", errFilesystemStopped, a.Mountpoint)}
}

type lostError struct {
	reason string
	err    error
}

func (e *lostError) Error() string        { return "disk attachment lost: " + e.err.Error() }
func (e *lostError) Unwrap() error        { return e.err }
func (e *lostError) Is(target error) bool { return target == ErrAttachmentLost }

// Reason is what the disk's owner reads of the loss.
func (e *lostError) Reason() string { return e.reason }

// Generation is a published generation of a disk: its number and the sha256
// of its stored index, which hostproto.DiskIndexKey names.
type Generation struct {
	Generation  int64  `json:"generation"`
	IndexSHA256 string `json:"index_sha256"`
}

// AttachRequest attaches a disk at Mountpoint.
type AttachRequest struct {
	DiskID    string
	SizeBytes int64
	// Base is the newest published generation; nil for a disk never
	// published, which attaches empty and is formatted.
	Base *Generation
	// Mountpoint is an absolute path, created if missing.
	Mountpoint string
}

// Published is an uploaded generation awaiting its record and commit.
type Published struct {
	Generation  int64
	IndexSHA256 string
	// AddedBytes counts the stored bytes of the frames this generation
	// added to the bucket.
	AddedBytes int64
}

// LocalDisk is a disk kept under the root.
type LocalDisk struct {
	DiskID string
	// Mountpoint is where the disk is attached, and empty when it is detached.
	Mountpoint string
	// Lost is what the disk's owner reads of why its last attachment stopped
	// working before it was released, and empty when it was released whole
	// or is still attached. The disk holds what had reached it.
	Lost string
}

// Engine operates the disks under one root directory.
type Engine struct {
	root    string
	bases   imagefsproto.DiskSourcesClient
	log     *slog.Logger
	silence time.Duration
}

// New returns an engine for the disks under root. bases, the host's
// snapshotter, serves their published generations. Unix socket paths under
// root are limited to 107 bytes, so root must be short.
func New(root string, bases imagefsproto.DiskSourcesClient, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Engine{root: filepath.Clean(root), bases: bases, log: logger, silence: silenceLimit}
}

const (
	toolDaemon    = "qemu-storage-daemon"
	toolImage     = "qemu-img"
	toolNBDClient = "nbd-client"
	toolMkfs      = "mkfs.ext4"
	toolResizeFS  = "resize2fs"
	toolRunUnit   = "systemd-run"
	sysModuleNBD  = "/sys/module/nbd"
	// systemdRunning exists while systemd is the init system.
	systemdRunning = "/run/systemd/system"
)

// Check reports what this host lacks to attach disks: a required tool, the
// nbd kernel module or systemd.
func Check() error {
	var missing []error
	for _, tool := range []string{toolDaemon, toolImage, toolNBDClient, toolMkfs, toolResizeFS, toolRunUnit} {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, fmt.Errorf("%s is not installed: %w", tool, err))
		}
	}
	if _, err := os.Stat(sysModuleNBD); err != nil {
		missing = append(missing, fmt.Errorf("the nbd kernel module is not loaded (%s is missing); load it at boot with nbds_max=128", sysModuleNBD))
	}
	if _, err := os.Stat(systemdRunning); err != nil {
		missing = append(missing, fmt.Errorf("systemd is not running (%s is missing); each disk's daemon runs in a systemd scope", systemdRunning))
	}
	if len(missing) > 0 {
		return fmt.Errorf("host cannot attach disks: %w", errors.Join(missing...))
	}
	return nil
}

func (e *Engine) paths(diskID string) (diskPaths, error) {
	if !imagefs.DiskID(diskID) {
		return diskPaths{}, fmt.Errorf("%w: disk id %q must be 1-128 letters, digits, underscores or hyphens", ErrInvalid, diskID)
	}
	return diskPaths{root: e.root, id: diskID}, nil
}
