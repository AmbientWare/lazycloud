package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	blockDeviceDir    = "/dev/disk/by-id"
	blockDevicePrefix = "nvme-Amazon_Elastic_Block_Store_"
	blockDeviceWait   = 2 * time.Minute
	blockDevicePoll   = 500 * time.Millisecond
	blockFilesystem   = "ext4"
	blockDataDir      = "data"

	blkidNothingFound = 2
)

var (
	errBlockVolumeUnformatted = errors.New("the block volume holds no filesystem and the server did not allow formatting it")
	errBlockVolumeForeign     = errors.New("the block volume holds something other than an ext4 filesystem")
	errBlockVolumeInUse       = errors.New("the block volume is still in use")
	errBlockVolumeNotMounted  = errors.New("the block volume is not mounted where the container expects it")
	errBlockLeaseUnreadable   = errors.New("the record of the container's block volume cannot be read")
	errBlockVolumeNotHeld     = errors.New("the container does not hold the block volume at that epoch")
)

var ec2VolumeID = regexp.MustCompile(`^vol-[0-9a-f]+$`)

type heldBlockVolume struct {
	VolumeID string `json:"volume_id"`
	Epoch    int64  `json:"epoch"`
}

func (a *Agent) blockLeaseDir() string {
	return filepath.Join(a.cfg.StateDir, "block-volumes", "leases")
}

func (a *Agent) blockLeaseFile(container string) string {
	return filepath.Join(a.blockLeaseDir(), container+".json")
}

func (a *Agent) blockMount(container string) string {
	return filepath.Join(a.cfg.StateDir, "block-volumes", "mounts", container)
}

func (c *container) attachBlockVolume(ctx context.Context, spec *hostproto.BlockVolumeMount) (mount.Mount, error) {
	target := spec.GetMountPath()
	if target == "/" || !filepath.IsAbs(target) {
		return mount.Mount{}, fmt.Errorf("a block volume mounts at an absolute directory, not %q", target)
	}
	held, formatAllowed, err := c.acquireBlockVolume(ctx)
	if err != nil {
		return mount.Mount{}, err
	}
	device, err := c.a.awaitBlockDevice(ctx, held.VolumeID)
	if err != nil {
		return mount.Mount{}, err
	}
	if err := prepareBlockFilesystem(ctx, device, formatAllowed); err != nil {
		return mount.Mount{}, err
	}
	mountpoint := c.a.blockMount(c.id)
	if err := mountBlockDevice(device, mountpoint); err != nil {
		return mount.Mount{}, err
	}
	if err := c.confirmBlockVolume(); err != nil {
		return mount.Mount{}, err
	}
	if err := ownBlockVolume(mountpoint); err != nil {
		return mount.Mount{}, err
	}
	if err := c.reportBlockVolumeMounted(ctx, held); err != nil {
		return mount.Mount{}, err
	}
	c.blockDevice = device
	return mount.Mount{Type: mount.TypeBind, Source: mountpoint, Target: target}, nil
}

func (c *container) grantBlockVolume(ctx context.Context) (*heldBlockVolume, bool, error) {
	call, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostproto.BlockVolumeCallTimeout)
	defer cancel()
	defer context.AfterFunc(c.a.drain, cancel)() //nolint:contextcheck // The agent's drain bounds the call; the start's context must not.
	grant, err := c.a.payload.AcquireBlockVolume(call, &hostproto.AcquireBlockVolumeRequest{ContainerId: c.id})
	if err != nil {
		return nil, false, err
	}
	held := &heldBlockVolume{VolumeID: grant.GetEc2VolumeId(), Epoch: grant.GetEpoch()}
	if !ec2VolumeID.MatchString(held.VolumeID) {
		return nil, false, status.Errorf(codes.Internal, "the server granted a block volume with the id %q", held.VolumeID)
	}
	c.mu.Lock()
	c.unreleased = true
	c.mu.Unlock()
	c.blockVolume.Store(held)
	if err := c.a.saveBlockLease(c.id, held); err != nil {
		return nil, false, status.Error(codes.Internal, err.Error())
	}
	return held, grant.GetFormatAllowed(), nil
}

func (c *container) acquireBlockVolume(ctx context.Context) (*heldBlockVolume, bool, error) {
	defer c.setWaitingForVolume(false)
	retry := hostproto.NewBackoff(time.Second, 15*time.Second)
	for {
		held, formatAllowed, err := c.grantBlockVolume(ctx)
		if err == nil {
			if err := ctx.Err(); err != nil {
				return nil, false, fmt.Errorf("acquire the block volume: %w", err)
			}
			return held, formatAllowed, nil
		}
		if !retryable(err) {
			return nil, false, fmt.Errorf("acquire the block volume: %w", err)
		}
		if status.Code(err) == codes.Aborted {
			c.setWaitingForVolume(true)
			retry.Reset()
		}
		c.log.Info("the block volume is not free yet; waiting", "error", err)
		if !hostproto.Sleep(ctx, retry.Next()) {
			return nil, false, fmt.Errorf("acquire the block volume: %w", ctx.Err())
		}
	}
}

func (c *container) setWaitingForVolume(waiting bool) {
	from, to := hostproto.ContainerPhase_CONTAINER_PHASE_WAITING_FOR_VOLUME, hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING
	if waiting {
		from, to = to, from
	}
	c.mu.Lock()
	changed := c.phase == from
	if changed {
		c.phase = to
	}
	c.mu.Unlock()
	if changed {
		c.report()
	}
}

func (c *container) reportBlockVolumeMounted(ctx context.Context, held *heldBlockVolume) error {
	retry := hostproto.NewBackoff(callRetryFirst, callRetryLimit)
	for {
		call, cancel := context.WithTimeout(ctx, hostproto.BlockVolumeCallTimeout)
		_, err := c.a.payload.ReportBlockVolumeMounted(call, &hostproto.ReportBlockVolumeMountedRequest{ContainerId: c.id, Epoch: held.Epoch})
		cancel()
		if err == nil {
			return nil
		}
		if !retryable(err) || !hostproto.Sleep(ctx, retry.Next()) {
			return fmt.Errorf("report the block volume mounted: %w", err)
		}
	}
}

func (c *container) confirmBlockVolume() error {
	held := c.blockVolume.Load()
	if held == nil {
		return nil
	}
	device, err := c.a.blockDevice(held.VolumeID)
	if err != nil {
		return fmt.Errorf("%w: %w", errBlockVolumeNotMounted, err)
	}
	return blockMounted(device, c.a.blockMount(c.id))
}

func (a *Agent) blockDevice(volume string) (string, error) {
	if !ec2VolumeID.MatchString(volume) {
		return "", fmt.Errorf("%q is not an EBS volume id", volume)
	}
	link := filepath.Join(cmp.Or(a.cfg.blockDevices, blockDeviceDir), blockDevicePrefix+strings.Replace(volume, "-", "", 1))
	device, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", fmt.Errorf("find the device of %s: %w", volume, err)
	}
	info, err := os.Stat(device)
	if err != nil {
		return "", fmt.Errorf("find the device of %s: %w", volume, err)
	}
	if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 {
		return "", fmt.Errorf("%s, which %s names, is not a block device", device, link)
	}
	return device, nil
}

func (a *Agent) awaitBlockDevice(ctx context.Context, volume string) (string, error) {
	deadline := time.Now().Add(blockDeviceWait)
	for {
		device, err := a.blockDevice(volume)
		if err == nil {
			return device, nil
		}
		if !errors.Is(err, fs.ErrNotExist) || time.Now().After(deadline) {
			return "", err
		}
		if !hostproto.Sleep(ctx, blockDevicePoll) {
			return "", fmt.Errorf("find the device of %s: %w", volume, ctx.Err())
		}
	}
}

func blockTool(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err != nil {
		return out, errs.Bytes(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errs.String()))
	}
	return out, errs.Bytes(), nil
}

// blkid exits 2 both when a device carries nothing it recognizes and when it
// could not read the device, and only the second writes to stderr. A device
// counts as empty only when it was read and blkid said nothing at all.
func blockSignature(ctx context.Context, device string) (string, error) {
	if err := readable(device); err != nil {
		return "", fmt.Errorf("probe the block volume: %w", err)
	}
	out, stderr, err := blockTool(ctx, "blkid", "-p", "-o", "export", device)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == blkidNothingFound && len(bytes.TrimSpace(stderr)) == 0 && len(bytes.TrimSpace(out)) == 0 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("probe the block volume: %w", err)
	}
	found := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			found[key] = value
		}
	}
	if kind := found["TYPE"]; kind != "" {
		return kind, nil
	}
	if table := found["PTTYPE"]; table != "" {
		return table + " partition table", nil
	}
	return "an unnamed signature", nil
}

func readable(device string) error {
	f, err := os.Open(device) //nolint:gosec // The device a by-id link of a validated EBS volume id names.
	if err != nil {
		return fmt.Errorf("open %s: %w", device, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := io.ReadFull(f, make([]byte, 4096)); err != nil {
		return fmt.Errorf("read %s: %w", device, err)
	}
	return nil
}

func prepareBlockFilesystem(ctx context.Context, device string, formatAllowed bool) error {
	signature, err := blockSignature(ctx, device)
	switch {
	case err != nil:
		return err
	case signature == blockFilesystem:
		return nil
	case signature != "":
		return fmt.Errorf("%w: %s holds %s", errBlockVolumeForeign, device, signature)
	case !formatAllowed:
		return fmt.Errorf("%w: %s", errBlockVolumeUnformatted, device)
	}
	return formatBlockVolume(ctx, device)
}

// A new ext4 filesystem has lost+found at its root, which a database engine
// refuses as a data directory, so the engine's directory is made with the
// filesystem and a format that did not finish leaves no half-made volume.
func formatBlockVolume(ctx context.Context, device string) error {
	seed, err := os.MkdirTemp("", "lazycloud-block-volume-")
	if err != nil {
		return fmt.Errorf("format the block volume: %w", err)
	}
	defer func() { _ = os.RemoveAll(seed) }()
	if err := os.Chmod(seed, 0o755); err != nil {
		return fmt.Errorf("format the block volume: %w", err)
	}
	if err := os.Mkdir(filepath.Join(seed, blockDataDir), 0o700); err != nil {
		return fmt.Errorf("format the block volume: %w", err)
	}
	if _, _, err := blockTool(ctx, "mkfs.ext4", "-q", "-E", "nodiscard", "-d", seed, device); err != nil {
		return fmt.Errorf("format the block volume: %w", err)
	}
	return nil
}

func ownBlockVolume(mountpoint string) error {
	root := int(hostproto.DatabaseRemapRoot)
	for _, dir := range []string{mountpoint, filepath.Join(mountpoint, blockDataDir)} {
		var stat unix.Stat_t
		err := unix.Lstat(dir, &stat)
		switch {
		case errors.Is(err, unix.ENOENT) && dir != mountpoint:
			if err := os.Mkdir(dir, 0o700); err != nil {
				return fmt.Errorf("create the block volume's engine directory: %w", err)
			}
		case err != nil:
			return fmt.Errorf("stat %s: %w", dir, err)
		case stat.Mode&unix.S_IFMT != unix.S_IFDIR:
			return fmt.Errorf("%s on the block volume is not a directory", dir)
		case dir != mountpoint && mapped(stat.Uid) && mapped(stat.Gid):
			continue
		case stat.Uid == hostproto.DatabaseRemapRoot && stat.Gid == hostproto.DatabaseRemapRoot:
			continue
		}
		if err := os.Lchown(dir, root, root); err != nil {
			return fmt.Errorf("give %s to container root: %w", dir, err)
		}
	}
	return nil
}

func mapped(id uint32) bool {
	return id >= hostproto.DatabaseRemapRoot && id-hostproto.DatabaseRemapRoot < hostproto.DatabaseRemapIDs
}

func deviceNumber(device string) (string, error) {
	var stat unix.Stat_t
	if err := unix.Stat(device, &stat); err != nil {
		return "", fmt.Errorf("stat %s: %w", device, err)
	}
	return fmt.Sprintf("%d:%d", unix.Major(stat.Rdev), unix.Minor(stat.Rdev)), nil
}

func mountBlockDevice(device, mountpoint string) error {
	number, err := deviceNumber(device)
	if err != nil {
		return err
	}
	mounts, err := hostproto.ReadMounts()
	if err != nil {
		return err
	}
	held := false
	for _, m := range mounts {
		switch {
		case m.Device == number && m.Path == mountpoint:
			held = true
		case m.Device == number || m.Path == mountpoint:
			return fmt.Errorf("%w: %s is mounted at %s", errBlockVolumeInUse, device, m.Path)
		}
	}
	if held {
		return nil
	}
	if err := os.MkdirAll(mountpoint, 0o700); err != nil {
		return fmt.Errorf("create the block volume's mountpoint: %w", err)
	}
	if err := unix.Mount(device, mountpoint, blockFilesystem, unix.MS_NOATIME|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
		return fmt.Errorf("mount %s at %s: %w", device, mountpoint, err)
	}
	return nil
}

func blockMounted(device, mountpoint string) error {
	number, err := deviceNumber(device)
	if err != nil {
		return fmt.Errorf("%w: %w", errBlockVolumeNotMounted, err)
	}
	mounts, err := hostproto.ReadMounts()
	if err != nil {
		return err
	}
	top := ""
	for _, m := range mounts {
		if m.Path == mountpoint {
			top = m.Device
		}
	}
	if top != number {
		return fmt.Errorf("%w: %s is not what is mounted at %s", errBlockVolumeNotMounted, device, mountpoint)
	}
	return nil
}

func (a *Agent) saveBlockLease(container string, held *heldBlockVolume) error {
	data, err := json.Marshal(held)
	if err != nil {
		return fmt.Errorf("encode the block volume lease: %w", err)
	}
	if err := os.MkdirAll(a.blockLeaseDir(), 0o700); err != nil {
		return fmt.Errorf("create the block volume lease directory: %w", err)
	}
	if err := hostproto.WriteFile(a.blockLeaseFile(container), data, 0o600); err != nil {
		return fmt.Errorf("record the block volume lease: %w", err)
	}
	return nil
}

func (a *Agent) loadBlockLease(container string) (*heldBlockVolume, error) {
	data, err := os.ReadFile(a.blockLeaseFile(container))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // A container without a block volume has no lease.
	}
	if err != nil {
		return nil, fmt.Errorf("read the block volume lease: %w", err)
	}
	held := &heldBlockVolume{}
	if err := json.Unmarshal(data, held); err != nil {
		return nil, fmt.Errorf("decode the block volume lease of %s: %w", container, err)
	}
	return held, nil
}

func (c *container) adoptBlockVolume() {
	held, err := c.a.loadBlockLease(c.id)
	if err == nil && held == nil {
		return
	}
	c.mu.Lock()
	c.unreleased = true
	c.mu.Unlock()
	c.blockVolume.Store(held)
	c.a.goOwned(func(ctx context.Context) {
		if err != nil {
			c.log.Error("reading the block volume lease failed; asking the server for the grant again", "error", err)
			if _, _, again := c.grantBlockVolume(ctx); again != nil {
				err = fmt.Errorf("%w: %w; asking for the grant again: %w", errBlockLeaseUnreadable, err, again)
			} else {
				err = nil
			}
		}
		if err == nil {
			err = c.confirmBlockVolume()
		}
		if err != nil {
			c.log.Error("an adopted container's block volume is not held and mounted; stopping it", "error", err)
			c.fail(ctx, err.Error())
		}
	})
}

func (c *container) holdExitForBlockVolume() {
	if _, err := os.Stat(c.a.blockLeaseFile(c.id)); errors.Is(err, os.ErrNotExist) {
		return
	}
	c.mu.Lock()
	c.unreleased = true
	c.mu.Unlock()
}

func (c *container) releaseBeforeExitReport(ctx context.Context) {
	if err := c.a.stopDocker(ctx, c.dockerName(), int(c.stopGrace.Seconds())); err != nil {
		c.log.Warn("stopping a container before its block volume is released failed", "error", err)
	}
	if _, err := os.Stat(c.a.blockLeaseFile(c.id)); !errors.Is(err, os.ErrNotExist) {
		c.a.requestRelease()
		return
	}
	if held := c.blockVolume.Load(); held != nil {
		if err := c.a.releaseBlockVolume(ctx, c.id, held); err != nil {
			c.log.Error("releasing a block volume whose lease was never recorded failed", "volume_id", held.VolumeID, "error", err)
		}
	}
	c.blockVolumeReleased()
}

func (c *container) blockVolumeReleased() {
	c.mu.Lock()
	held := c.unreleased
	c.unreleased = false
	c.mu.Unlock()
	if held {
		c.report()
	}
}

func (a *Agent) releaseBlockVolumes(ctx context.Context) {
	entries, err := os.ReadDir(a.blockLeaseDir())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		a.log.Warn("listing block volume leases failed", "error", err)
		return
	}
	for _, entry := range entries {
		container, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !isUUID(container) {
			continue
		}
		c := a.lookup(container)
		if c != nil && !c.hasExited() {
			continue
		}
		held, err := a.loadBlockLease(container)
		if err != nil {
			held, err = a.recoverBlockLease(ctx, c, container, err)
		}
		if err == nil {
			err = a.releaseBlockVolume(ctx, container, held)
		}
		if err != nil {
			a.log.Warn("releasing a block volume failed; retrying", "container_id", container, "error", err)
			if c != nil {
				c.blockVolumeStuck()
			}
			continue
		}
		if c != nil {
			c.blockVolumeReleased()
		}
	}
}

func (a *Agent) recoverBlockLease(ctx context.Context, c *container, id string, unreadable error) (*heldBlockVolume, error) {
	if c != nil {
		if held := c.blockVolume.Load(); held != nil {
			return held, nil
		}
	}
	call, cancel := context.WithTimeout(ctx, hostproto.BlockVolumeCallTimeout)
	defer cancel()
	grant, err := a.payload.AcquireBlockVolume(call, &hostproto.AcquireBlockVolumeRequest{ContainerId: id})
	switch code := status.Code(err); {
	case err == nil && ec2VolumeID.MatchString(grant.GetEc2VolumeId()):
		return &heldBlockVolume{VolumeID: grant.GetEc2VolumeId(), Epoch: grant.GetEpoch()}, nil
	case err == nil:
		return nil, fmt.Errorf("%w: %w; the server granted a block volume with the id %q", errBlockLeaseUnreadable, unreadable, grant.GetEc2VolumeId())
	case code == codes.NotFound || code == codes.FailedPrecondition:
		a.log.Error("a block volume lease cannot be read and the server has no volume held for its container; unmounting it",
			"container_id", id, "error", unreadable)
		return nil, nil //nolint:nilnil // No grant is left to release.
	}
	return nil, fmt.Errorf("%w: %w; asking for the grant again: %w", errBlockLeaseUnreadable, unreadable, err)
}

func (c *container) blockVolumeStuck() {
	c.mu.Lock()
	changed := c.heldPhase == hostproto.ContainerPhase_CONTAINER_PHASE_READY
	if changed {
		c.heldPhase = hostproto.ContainerPhase_CONTAINER_PHASE_UNHEALTHY
	}
	c.mu.Unlock()
	if changed {
		c.report()
	}
}

// The release tells the server another host may attach the volume, so it is
// sent only once no mount of the filesystem is left in any mount namespace.
func (a *Agent) releaseBlockVolume(ctx context.Context, container string, held *heldBlockVolume) error {
	inspect, err := a.docker.ContainerInspect(ctx, dockerName(container), client.ContainerInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("inspect the container: %w", err)
	case inspect.Container.State == nil || inspect.Container.State.Running:
		return fmt.Errorf("%w: its container has not exited", errBlockVolumeInUse)
	}
	mountpoint := a.blockMount(container)
	if err := unmountBlockVolume(mountpoint); err != nil {
		return err
	}
	if held != nil && !a.blockVolumeGrantedAgain(container, held) {
		if err := a.blockDeviceFree(held.VolumeID); err != nil {
			return err
		}
		_, err = a.payload.ReleaseBlockVolume(ctx, &hostproto.ReleaseBlockVolumeRequest{ContainerId: container, Epoch: held.Epoch})
		if err != nil && !fenced(err) && status.Code(err) != codes.NotFound {
			return fmt.Errorf("release: %w", err)
		}
	}
	if err := os.Remove(mountpoint); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the block volume's mountpoint: %w", err)
	}
	if err := os.Remove(a.blockLeaseFile(container)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the block volume lease: %w", err)
	}
	return nil
}

// The server grants a volume again only after it took the release, so a
// later grant here means this lease's release arrived and its answer was lost.
func (a *Agent) blockVolumeGrantedAgain(container string, held *heldBlockVolume) bool {
	for _, c := range a.trackedContainers() {
		if other := c.blockVolume.Load(); c.id != container && other != nil && other.VolumeID == held.VolumeID && other.Epoch > held.Epoch {
			return true
		}
	}
	return false
}

func unmountBlockVolume(mountpoint string) error {
	mounted := func() (bool, error) {
		mounts, err := hostproto.ReadMounts()
		if err != nil {
			return false, err
		}
		for _, m := range mounts {
			if m.Path == mountpoint {
				return true, nil
			}
		}
		return false, nil
	}
	is, err := mounted()
	if err != nil || !is {
		return err
	}
	if err := unix.Unmount(mountpoint, 0); err != nil {
		return fmt.Errorf("%w: unmount %s: %w", errBlockVolumeInUse, mountpoint, err)
	}
	if is, err = mounted(); err != nil {
		return err
	}
	if is {
		return fmt.Errorf("%w: %s is still a mount", errBlockVolumeInUse, mountpoint)
	}
	return nil
}

// An exclusive open of a block device fails with EBUSY while any mount
// namespace still has it mounted, which this namespace's mount table cannot
// show for a container's own bind of it.
func (a *Agent) blockDeviceFree(volume string) error {
	device, err := a.blockDevice(volume)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	fd, err := unix.Open(device, unix.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.EBUSY) {
		return fmt.Errorf("%w: %s is held open or mounted", errBlockVolumeInUse, device)
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", device, err)
	}
	if err := unix.Close(fd); err != nil {
		return fmt.Errorf("close %s: %w", device, err)
	}
	return nil
}

func (a *Agent) resizeBlockVolume(command string, resize *hostproto.ResizeBlockVolume) {
	c := a.lookup(resize.GetContainerId())
	if c == nil || !c.resizing.CompareAndSwap(false, true) {
		return
	}
	a.goOwned(func(ctx context.Context) {
		defer c.resizing.Store(false)
		err := c.growBlockVolume(ctx, resize)
		if errors.Is(err, errBlockVolumeNotHeld) || ctx.Err() != nil {
			return
		}
		req := &hostproto.RecordBlockVolumeGrowFailureRequest{ContainerId: c.id, Epoch: resize.GetEpoch()}
		if err != nil {
			c.log.Error("growing the block volume's filesystem failed", "size_gib", resize.GetSizeGib(), "error", err)
			req.Failure = &hostproto.BlockVolumeGrowFailure{Message: err.Error()}
		}
		call, cancel := context.WithTimeout(ctx, hostproto.BlockVolumeCallTimeout)
		_, recordErr := a.payload.RecordBlockVolumeGrowFailure(call, req)
		cancel()
		if recordErr != nil && !fenced(recordErr) {
			c.log.Warn("recording the outcome of growing the block volume's filesystem failed", "error", recordErr)
			return
		}
		if err != nil {
			return
		}
		a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_Ack{Ack: &hostproto.Ack{CommandId: command}}})
	})
}

// blockVolumeUsage is what the container's volume holds and its
// filesystem's size as an unprivileged writer sees them, so the blocks ext4
// reserves for root count as used. Both are zero without a mounted volume.
func (c *container) blockVolumeUsage() (used, total int64) {
	if c.blockVolume.Load() == nil {
		return 0, 0
	}
	mountpoint := c.a.blockMount(c.id)
	var at, above unix.Stat_t
	if unix.Stat(mountpoint, &at) != nil || unix.Stat(filepath.Dir(mountpoint), &above) != nil || at.Dev == above.Dev {
		return 0, 0
	}
	var st unix.Statfs_t
	if err := unix.Statfs(mountpoint, &st); err != nil || st.Bsize <= 0 {
		return 0, 0
	}
	total = statfsBytes(&st)
	free := int64(min(st.Bavail, st.Blocks)) * st.Bsize //nolint:gosec // no more than the filesystem's size, which fits
	return total - free, total
}

func (c *container) growBlockVolume(ctx context.Context, resize *hostproto.ResizeBlockVolume) error {
	held := c.blockVolume.Load()
	if held == nil || held.Epoch != resize.GetEpoch() || c.hasExited() {
		return errBlockVolumeNotHeld
	}
	device, err := c.a.blockDevice(held.VolumeID)
	if err != nil {
		return err
	}
	want := int64(resize.GetSizeGib()) << 30
	deadline := time.Now().Add(blockDeviceWait)
	for {
		size, err := blockDeviceBytes(device)
		if err != nil {
			return err
		}
		if size >= want {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s still has %d bytes, not the %d GiB it was enlarged to", device, size, resize.GetSizeGib())
		}
		if !hostproto.Sleep(ctx, blockDevicePoll) {
			return fmt.Errorf("wait for %s to grow: %w", device, ctx.Err())
		}
	}
	if err := c.confirmBlockVolume(); err != nil {
		return err
	}
	if _, _, err := blockTool(ctx, "resize2fs", device); err != nil {
		return fmt.Errorf("grow the filesystem: %w", err)
	}
	return nil
}

func blockDeviceBytes(device string) (int64, error) {
	f, err := os.Open(device) //nolint:gosec // The device a by-id link of a validated EBS volume id names.
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", device, err)
	}
	defer func() { _ = f.Close() }()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("size %s: %w", device, err)
	}
	return size, nil
}
