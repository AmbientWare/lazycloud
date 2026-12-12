package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/moby/moby/api/types/mount"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/diskengine"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	publishEvery   = 2 * time.Minute
	statusEvery    = 5 * time.Second
	acquireWait    = 5 * time.Minute
	readGrantRenew = 30 * time.Minute
)

type heldDisk struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	Token     []byte `json:"token"`
	reported  bool
	read      *imagefsproto.BucketGrant
}

type diskSet struct {
	mu    sync.Mutex
	disks []*heldDisk
}

func (a *Agent) leaseDir() string { return filepath.Join(a.cfg.StateDir, "disks", "leases") }

func (a *Agent) leaseFile(container string) string {
	return filepath.Join(a.leaseDir(), container+".json")
}

func (a *Agent) diskMount(container, disk string) string {
	return filepath.Join(a.cfg.StateDir, "disks", "mounts", container, disk)
}

type diskLocks struct {
	mu    sync.Mutex
	locks map[string]*diskLock
}

type diskLock struct {
	sync.Mutex
	users int
}

func (l *diskLocks) lock(disk string) (unlock func()) {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*diskLock{}
	}
	d := l.locks[disk]
	if d == nil {
		d = &diskLock{}
		l.locks[disk] = d
	}
	d.users++
	l.mu.Unlock()
	d.Lock()
	return func() {
		d.Unlock()
		l.mu.Lock()
		if d.users--; d.users == 0 {
			delete(l.locks, disk)
		}
		l.mu.Unlock()
	}
}

func (a *Agent) diskStore(workspace string) (diskengine.Store, error) {
	loc, err := a.volumes.location(workspace)
	if err != nil {
		return diskengine.Store{}, err
	}
	return diskengine.Store{
		Endpoint: loc.Endpoint, Region: loc.Region, Bucket: loc.Bucket, ForcePathStyle: loc.PathStyle,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return a.volumes.credentials(workspace) }),
	}, nil
}

func diskSlots(diskErr error) int32 {
	if diskErr != nil {
		return 0
	}
	if err := os.MkdirAll(layersource.DiskRoot, 0o700); err != nil {
		return 0
	}
	var st unix.Statfs_t
	if err := unix.Statfs(layersource.DiskRoot, &st); err != nil {
		return 0
	}
	return arith.ClampInt32(hostproto.DiskSlots(statfsBytes(&st)))
}

func (c *container) attachDisks(ctx context.Context, specs []*hostproto.DiskAttachment, devbox bool) ([]mount.Mount, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	if c.a.diskErr != nil {
		return nil, tell("this machine cannot attach disks", fmt.Errorf("this host cannot attach disks: %w", c.a.diskErr))
	}
	var binds []mount.Mount
	for _, spec := range specs {
		target := spec.GetMountPath()
		switch {
		case target == "/" && devbox:
			target = devboxRoot
		case target == "/" || !filepath.IsAbs(target):
			return nil, tell(reason(fmt.Sprintf("disk %s mounts at an absolute directory, not %q", spec.GetName(), spec.GetMountPath())), nil)
		}
		ctx, span := telemetry.Start(ctx, "agent.disk_attach", trace.WithAttributes(attribute.String("lazycloud.disk", spec.GetName())))
		source, err := c.attachDisk(ctx, spec.GetName())
		telemetry.Fail(span, err)
		if err != nil {
			return nil, failing(fmt.Errorf("attach disk %s: %w", spec.GetName(), err), reason(fmt.Sprintf("disk %s could not be attached on its machine", spec.GetName())))
		}
		binds = append(binds, mount.Mount{Type: mount.TypeBind, Source: source, Target: target})
	}
	c.a.goOwned(func(context.Context) { c.publishLoop(c.work) }) //nolint:contextcheck // Publishing lasts as long as the container's work.
	return binds, nil
}

func (c *container) attachDisk(ctx context.Context, name string) (string, error) {
	lease, err := c.acquire(ctx, name)
	if err != nil {
		return "", err
	}
	held := &heldDisk{ID: lease.GetDiskId(), Name: name, Workspace: lease.GetWorkspaceId(), Token: lease.GetLeaseToken(), read: lease.GetRead()}
	c.disks.mu.Lock()
	c.disks.disks = append(c.disks.disks, held)
	err = c.a.saveLeases(c.id, c.disks.disks)
	c.disks.mu.Unlock()
	if err != nil {
		return "", err
	}
	if err := c.a.grantRead(ctx, c.id, held); err != nil {
		return "", err
	}
	request := diskengine.AttachRequest{DiskID: held.ID, SizeBytes: lease.GetSizeBytes(), Mountpoint: c.a.diskMount(c.id, held.ID)}
	if g := lease.GetGeneration(); g != nil {
		request.Base = &diskengine.Generation{Generation: g.GetGeneration(), IndexSHA256: g.GetIndexSha256()}
	}
	if err := c.a.diskEngine.Attach(ctx, request); err != nil {
		return "", err
	}
	return request.Mountpoint, nil
}

func (a *Agent) grantRead(ctx context.Context, container string, d *heldDisk) error {
	if _, err := a.renewRead(ctx, container, d); err != nil {
		return err
	}
	return a.passReadToSnapshotter(ctx, d)
}

func (a *Agent) refreshRead(ctx context.Context, container string, d *heldDisk) error {
	renewed, err := a.renewRead(ctx, container, d)
	if err != nil || !renewed {
		return err
	}
	return a.passReadToSnapshotter(ctx, d)
}

func (a *Agent) renewRead(ctx context.Context, container string, d *heldDisk) (bool, error) {
	if d.read != nil && time.Until(d.read.GetExpiresAt().AsTime()) >= readGrantRenew {
		return false, nil
	}
	g, err := a.payload.GrantDiskRead(ctx, &hostproto.GrantDiskReadRequest{ContainerId: container, DiskId: d.ID, LeaseToken: d.Token})
	if err != nil {
		return false, fmt.Errorf("grant reads of disk %s: %w", d.Name, err)
	}
	d.read = g.GetGrant()
	return true, nil
}

func (a *Agent) passReadToSnapshotter(ctx context.Context, d *heldDisk) error {
	if _, err := a.layers.client.Disks.GrantDisk(ctx, &imagefsproto.GrantDiskRequest{DiskId: d.ID, Grant: d.read}); err != nil {
		return fmt.Errorf("grant reads of disk %s to the snapshotter: %w", d.Name, err)
	}
	return nil
}

func (c *container) acquire(ctx context.Context, name string) (*hostproto.AcquireDiskResponse, error) {
	deadline := time.Now().Add(acquireWait)
	retry := hostproto.NewBackoff(time.Second, 15*time.Second)
	for {
		lease, err := c.a.payload.AcquireDisk(ctx, &hostproto.AcquireDiskRequest{ContainerId: c.id, Name: name})
		if err == nil {
			return lease, nil
		}
		if (status.Code(err) != codes.Aborted && !retryable(err)) || time.Now().After(deadline) {
			return nil, fmt.Errorf("acquire disk %s: %w", name, refusalOf(err))
		}
		c.log.Info("disk is held elsewhere; waiting", "disk", name, "error", err)
		if !hostproto.Sleep(ctx, retry.Next()) {
			return nil, fmt.Errorf("acquire disk %s: %w", name, ctx.Err())
		}
	}
}

func (a *Agent) saveLeases(container string, disks []*heldDisk) error {
	if len(disks) == 0 {
		if err := os.Remove(a.leaseFile(container)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove disk leases: %w", err)
		}
		return nil
	}
	data, err := json.Marshal(disks)
	if err != nil {
		return fmt.Errorf("encode disk leases: %w", err)
	}
	if err := os.MkdirAll(a.leaseDir(), 0o700); err != nil {
		return fmt.Errorf("create lease directory: %w", err)
	}
	if err := hostproto.WriteFile(a.leaseFile(container), data, 0o600); err != nil {
		return fmt.Errorf("record disk leases: %w", err)
	}
	return nil
}

func (a *Agent) loadLeases(container string) ([]*heldDisk, error) {
	data, err := os.ReadFile(a.leaseFile(container))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read disk leases: %w", err)
	}
	var disks []*heldDisk
	if err := json.Unmarshal(data, &disks); err != nil {
		return nil, fmt.Errorf("decode disk leases of %s: %w", container, err)
	}
	return disks, nil
}

func (c *container) publishLoop(ctx context.Context) {
	ticker := time.NewTicker(statusEvery)
	defer ticker.Stop()
	reclaiming, stopping := c.a.reclaiming, c.claims.Done()
	due := time.Now().Add(publishEvery)
	for {
		now := false
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-reclaiming:
			reclaiming, now = nil, true
		case <-stopping:
			stopping = nil
		}
		if time.Now().After(due) {
			now, due = true, time.Now().Add(publishEvery)
		}
		c.disks.mu.Lock()
		disks := append([]*heldDisk(nil), c.disks.disks...)
		c.disks.mu.Unlock()
		for _, d := range disks {
			if !c.tendDisk(ctx, d, now) {
				return
			}
		}
	}
}

// lostDisk tells the disk's owner that its attachment stopped working for
// cause before the disk was released.
func lostDisk(d *heldDisk, cause reason) reason {
	return "disk " + reason(d.Name) + " stopped being served: " + cause + "; what reached it is saved"
}

// diskLostOf is what the disk's owner reads of err, which says the disk's
// attachment was lost.
func diskLostOf(d *heldDisk, err error) reason {
	return lostDisk(d, reasonOf(err, "the machine stopped serving it"))
}

func (c *container) tendDisk(ctx context.Context, d *heldDisk, now bool) bool {
	dirty, stalled, err := c.a.diskEngine.Status(ctx, d.ID)
	lost := errors.Is(err, diskengine.ErrAttachmentLost)
	switch {
	case lost:
		c.fail(ctx, diskLostOf(d, err))
	case err != nil:
		c.log.Warn("reading a disk's status failed", "disk", d.Name, "error", err)
		return true
	}
	if now || lost || dirty >= hostproto.DiskDirtyBytes/2 {
		err = c.a.publish(ctx, c.id, d, false)
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			c.log.Warn("publishing disk failed; retrying next round", "disk", d.Name, "error", err)
		}
		if errors.Is(err, diskengine.ErrAttachmentLost) {
			c.fail(ctx, diskLostOf(d, err))
		}
		c.a.reportDisk(ctx, c.id, d, hostproto.DiskOperation_DISK_OPERATION_PUBLISH, err)
		if dirty, stalled, err = c.a.diskEngine.Status(ctx, d.ID); err != nil {
			return true
		}
	} else if err := c.a.refreshRead(ctx, c.id, d); err != nil {
		c.log.Warn("granting a disk's reads failed", "disk", d.Name, "error", err)
	}
	if stall := dirty >= hostproto.DiskDirtyBytes && c.claims.Err() == nil; stall != stalled {
		if err := c.a.diskEngine.Stall(ctx, d.ID, stall); err != nil {
			c.log.Warn("stalling or resuming a disk's writes failed", "disk", d.Name, "stall", stall, "error", err)
		}
	}
	return true
}

func (a *Agent) publish(ctx context.Context, container string, d *heldDisk, final bool) error {
	defer a.diskLocks.lock(d.ID)()
	store, err := a.diskStore(d.Workspace)
	if err != nil {
		return err
	}
	if err := a.grantRead(ctx, container, d); err != nil {
		return err
	}
	sealErr := a.diskEngine.Seal(ctx, d.ID)
	if sealErr != nil && !errors.Is(sealErr, diskengine.ErrAttachmentLost) {
		return fmt.Errorf("seal: %w", sealErr)
	}
	published, err := a.diskEngine.Publish(ctx, d.ID, store, final)
	if err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	if published != nil {
		recorded, err := a.payload.RecordDiskGeneration(ctx, &hostproto.RecordDiskGenerationRequest{
			ContainerId: container, DiskId: d.ID, LeaseToken: d.Token, AddedBytes: published.AddedBytes,
			Generation: &hostproto.DiskGeneration{Generation: published.Generation, IndexSha256: published.IndexSHA256},
		})
		if err != nil {
			return fmt.Errorf("record generation %d: %w", published.Generation, err)
		}
		orphans := make([]diskengine.Generation, len(recorded.GetOrphans()))
		for i, o := range recorded.GetOrphans() {
			orphans[i] = diskengine.Generation{Generation: o.GetGeneration(), IndexSHA256: o.GetIndexSha256()}
		}
		if err := a.diskEngine.CommitPublished(ctx, d.ID, published.Generation, orphans); err != nil {
			return fmt.Errorf("commit generation %d: %w", published.Generation, err)
		}
	}
	err = a.diskEngine.Collect(ctx, d.ID, store, func(ctx context.Context, generation int64, keys []string, bytes int64) error {
		_, err := a.payload.CollectDisk(ctx, &hostproto.CollectDiskRequest{
			ContainerId: container, DiskId: d.ID, LeaseToken: d.Token, Generation: generation, Keys: keys, RemovedBytes: bytes,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("collect: %w", err)
	}
	return sealErr
}

func fenced(err error) bool { return status.Code(err) == codes.FailedPrecondition }

func nothingLeftToPublish(err error) bool {
	return fenced(err) || errors.Is(err, diskengine.ErrNoLocalState) || errors.Is(err, diskengine.ErrAttachmentLost)
}

func (a *Agent) release(ctx context.Context, container string, d *heldDisk) error {
	var local *diskengine.LocalDisk
	if a.diskErr == nil {
		var err error
		if local, err = a.localDisk(ctx, d.ID); err != nil {
			return err
		}
		if local != nil {
			if err = a.publish(ctx, container, d, true); nothingLeftToPublish(err) {
				err = nil
			}
		}
		if err == nil {
			err = a.diskEngine.Detach(ctx, d.ID)
		}
		if err != nil {
			return err
		}
		// The publish or the detach may be what found the attachment lost.
		if local, err = a.localDisk(ctx, d.ID); err != nil {
			return err
		}
	}
	req := &hostproto.ReleaseDiskRequest{ContainerId: container, DiskId: d.ID, LeaseToken: d.Token}
	if local != nil && local.Lost != "" {
		req.Lost = string(lostDisk(d, reason(local.Lost)))
	}
	_, err := a.payload.ReleaseDisk(ctx, req)
	if err != nil && !fenced(err) {
		return fmt.Errorf("release: %w", err)
	}
	if local != nil {
		if err := a.diskEngine.Evict(d.ID); err != nil { //nolint:contextcheck // A local file removal.
			return fmt.Errorf("delete the local copy: %w", err)
		}
	}
	return nil
}

func (a *Agent) reportDisk(ctx context.Context, container string, d *heldDisk, operation hostproto.DiskOperation, failure error) {
	if (failure == nil && d.reported) || fenced(failure) || ctx.Err() != nil {
		return
	}
	req := &hostproto.RecordDiskFailureRequest{ContainerId: container, DiskId: d.ID, LeaseToken: d.Token}
	if failure != nil {
		why := reasonOf(failure, "the machine could not save the disk's latest writes and will try again")
		req.Failure = &hostproto.DiskFailure{Operation: operation, Message: string(why)}
	}
	if _, err := a.payload.RecordDiskFailure(ctx, req); err != nil && !fenced(err) {
		a.log.Warn("recording a disk failure failed", "disk_id", d.ID, "error", err)
		return
	}
	d.reported = failure == nil
}

// localDisk describes the disk's local copy, nil when the host keeps none.
func (a *Agent) localDisk(ctx context.Context, disk string) (*diskengine.LocalDisk, error) {
	disks, err := a.diskEngine.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list local disks: %w", err)
	}
	for _, d := range disks {
		if d.DiskID == disk {
			return &d, nil
		}
	}
	return nil, nil
}

func (a *Agent) releaseLeases(ctx context.Context) {
	entries, err := os.ReadDir(a.leaseDir())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		a.log.Warn("listing disk leases failed", "error", err)
		return
	}
	for _, entry := range entries {
		container, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !isUUID(container) {
			continue
		}
		if c := a.lookup(container); c != nil && !c.hasExited() {
			continue
		}
		disks, err := a.loadLeases(container)
		if err != nil {
			a.log.Error("reading disk leases failed", "container_id", container, "error", err)
			continue
		}
		var kept []*heldDisk
		for _, d := range disks {
			if err := a.release(ctx, container, d); err != nil {
				a.log.Warn("releasing a disk failed; retrying", "container_id", container, "disk", d.Name, "error", err)
				a.reportDisk(ctx, container, d, hostproto.DiskOperation_DISK_OPERATION_RELEASE, err)
				kept = append(kept, d)
			}
		}
		if err := a.saveLeases(container, kept); err != nil {
			a.log.Error("recording disk leases failed", "container_id", container, "error", err)
		}
	}
}

func (a *Agent) releaseLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		a.releaseLeases(ctx)
		a.releaseBlockVolumes(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-a.releaseNow:
		}
	}
}

func (a *Agent) requestRelease() {
	select {
	case a.releaseNow <- struct{}{}:
	default:
	}
}

func (a *Agent) recoverDisks(ctx context.Context) {
	if a.diskErr != nil {
		return
	}
	disks, err := a.diskEngine.List(ctx)
	if err != nil {
		a.log.Warn("listing local disks failed", "error", err)
		return
	}
	running := map[string]bool{}
	for _, c := range a.trackedContainers() {
		if c.hasExited() {
			continue
		}
		c.disks.mu.Lock()
		for _, d := range c.disks.disks {
			running[d.ID] = true
		}
		c.disks.mu.Unlock()
	}
	for _, d := range disks {
		if d.Attached && !running[d.DiskID] {
			if err := a.diskEngine.Recover(ctx, d.DiskID); err != nil {
				a.log.Warn("recovering a disk failed", "disk_id", d.DiskID, "error", err)
			}
		}
	}
}
