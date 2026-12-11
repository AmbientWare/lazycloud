package agent

import (
	"bytes"
	"cmp"
	"context"
	securerand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	systemd "github.com/coreos/go-systemd/v22/dbus"
	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
)

const (
	labelWorkspace  = "lazycloud.workspace"
	grantWait       = time.Minute
	mountWait       = 30 * time.Second
	mountPoll       = 100 * time.Millisecond
	mountOutputPoll = 500 * time.Millisecond
	// certificateFailure starts Go's error for a store certificate the
	// trust bundle does not verify, which GeeseFS retries as it retries
	// any request; no retry passes it.
	certificateFailure = "tls: failed to verify certificate"
	// GeeseFS reads ahead of every reader and holds what it read in a cache
	// of geesefsMemoryMiB, and its runtime collects garbage before
	// geesefsGoMemoryMiB. Its memory grows with the readers' readahead,
	// which a read never waits for: the alternative, --use-enomem, fails
	// reads past the cache, and a failed read of a mapped file is SIGBUS.
	// Readahead starts at 8 MiB per file and grows to 32 MiB in 8 MiB parts
	// once a read passes 1 MiB, so a loader reading tensor by tensor gets
	// full speed from its first read. Four large readers at once peak at 366
	// MiB and 128 small readers plus 8 streams of 256 MiB at 707 MiB, inside
	// hostproto.MounterMemoryBytes; GeeseFS's defaults reached 2 GiB.
	geesefsMemoryMiB          = 128
	geesefsGoMemoryMiB        = 320
	geesefsReadAheadKiB       = 8 << 10
	geesefsReadAheadBigKiB    = 32 << 10
	geesefsReadAheadPartKiB   = 8 << 10
	geesefsLargeReadCutoffKiB = 1 << 10
	mounterPidsLimit          = 1024
	mounterConcurrency        = 4
	// mounterFlushSeconds bounds how long a stopping mounter has to store
	// what it still holds before Docker kills it. GeeseFS finishes renames
	// in the background, and renaming a file of gigabytes is a server-side
	// copy that runs for minutes.
	mounterFlushSeconds = 600
	grantMargin         = time.Minute
	volumeTraceWindow   = 10 * time.Minute
)

type volumes struct {
	a       *Agent
	sources imagefsproto.VolumeSourcesClient

	mu      sync.Mutex
	granted map[string]chan struct{}
	mounts  map[string][]*mounter
	peers   map[string][]string
	bus     *systemd.Conn
	// storage is the names the granted buckets are reached at, which the
	// egress count leaves out.
	storage      map[string]struct{}
	storageNamed chan struct{}
}

type mounter struct {
	name, dir, id        string
	container, workspace string
	exited               chan struct{}

	underVolumesMu struct {
		up, stopping bool
	}
}

func newVolumes(a *Agent) *volumes {
	return &volumes{
		a: a, granted: map[string]chan struct{}{}, mounts: map[string][]*mounter{}, peers: map[string][]string{},
		storage: map[string]struct{}{}, storageNamed: make(chan struct{}, 1),
	}
}

// storageHost is the name a grant's bucket is reached at.
func storageHost(g *hostproto.StorageGrant) (string, error) {
	endpoint, err := url.Parse(g.GetEndpoint())
	if err != nil || endpoint.Hostname() == "" {
		return "", fmt.Errorf("storage endpoint %q names no host", g.GetEndpoint())
	}
	if g.GetForcePathStyle() {
		return endpoint.Hostname(), nil
	}
	return g.GetBucket() + "." + endpoint.Hostname(), nil
}

func (v *volumes) storageHosts() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Sorted(maps.Keys(v.storage))
}

func (v *volumes) storageDir(workspace string) string {
	return filepath.Join(v.a.cfg.StateDir, "storage", workspace)
}

func (v *volumes) mountDir() string { return filepath.Join(v.a.cfg.StateDir, "mounts") }

func (v *volumes) newMounter(name, container, workspace string) *mounter {
	return &mounter{name: name, dir: filepath.Join(v.mountDir(), name), container: container, workspace: workspace, exited: make(chan struct{})}
}

func mounterName(container string, n int) string {
	return "lazycloud-mount-" + container + "-" + strconv.Itoa(n)
}

func (v *volumes) grantChannelLocked(workspace string) chan struct{} {
	ch, ok := v.granted[workspace]
	if !ok {
		ch = make(chan struct{})
		v.granted[workspace] = ch
	}
	return ch
}

func (v *volumes) markGrantedLocked(workspace string) {
	ch := v.grantChannelLocked(workspace)
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// processCredentials is the AWS credential_process output GeeseFS reads,
// again whenever the previous one expires.
type processCredentials struct {
	Version         int    `json:"Version"`
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	SessionToken    string `json:"SessionToken,omitempty"`
	// Expiration is absent for keys that do not expire, such as a cloud
	// bucket's own.
	Expiration string `json:"Expiration,omitempty"`
}

func writeCredentials(dir string, creds processCredentials, keep bool) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create credential directory: %w", err)
	}
	data, err := json.Marshal(creds) //nolint:gosec // The 0600 file GeeseFS reads its key from.
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	place := os.Rename
	if keep {
		place = os.Link
	}
	if err := hostproto.PlaceFile(filepath.Join(dir, "credentials.json"), bytes.NewReader(data), 0o600, place); err != nil {
		return fmt.Errorf("write credentials: %w", err)
	}
	config := filepath.Join(dir, "config")
	if _, err := os.Stat(config); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	text := "[default]\ncredential_process = cat /creds/credentials.json\n"
	if err := hostproto.WriteFile(config, []byte(text), 0o644); err != nil {
		return fmt.Errorf("write credential config: %w", err)
	}
	return nil
}

func (v *volumes) grant(g *hostproto.StorageGrant) error {
	workspace := g.GetWorkspaceId()
	if !isUUID(workspace) {
		return fmt.Errorf("storage grant for %q: not a workspace id", workspace)
	}
	if g.GetEndpoint() == "" || g.GetBucket() == "" {
		return fmt.Errorf("storage grant for %s names no endpoint or bucket", workspace)
	}
	host, err := storageHost(g)
	if err != nil {
		return fmt.Errorf("storage grant for %s: %w", workspace, err)
	}
	dir := v.storageDir(workspace)
	if err := writeCredentials(dir, processCredentials{
		Version: 1, AccessKeyID: g.GetAccessKeyId(), SecretAccessKey: g.GetSecretAccessKey(),
		SessionToken: g.GetSessionToken(), Expiration: g.GetExpiresAt().AsTime().UTC().Format(time.RFC3339),
	}, false); err != nil {
		return err
	}
	location, err := json.Marshal(bucketLocation{
		Endpoint: g.GetEndpoint(), Region: g.GetRegion(), Bucket: g.GetBucket(), PathStyle: g.GetForcePathStyle(), PeerKey: g.GetPeerKey(),
	})
	if err != nil {
		return fmt.Errorf("encode grant: %w", err)
	}
	if err := hostproto.WriteFile(filepath.Join(dir, "location.json"), location, 0o600); err != nil {
		return fmt.Errorf("write bucket location: %w", err)
	}
	v.mu.Lock()
	v.markGrantedLocked(workspace)
	v.storage[host] = struct{}{}
	v.mu.Unlock()
	signal(v.storageNamed)
	return nil
}

func (v *volumes) grantVolumes(ctx context.Context, workspace, container, key string) error {
	c, err := v.credentials(workspace)
	if err != nil {
		return err
	}
	loc, err := v.location(workspace)
	if err != nil {
		return err
	}
	v.mu.Lock()
	peers := v.peers[workspace]
	v.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, grantTimeout)
	defer cancel()
	if _, err := v.sources.GrantVolumes(ctx, &imagefsproto.GrantVolumesRequest{WorkspaceId: workspace, ContainerId: container, Key: key, Peers: peers, Grant: &imagefsproto.BucketGrant{
		Endpoint: loc.Endpoint, Region: loc.Region, Bucket: loc.Bucket, ForcePathStyle: loc.PathStyle,
		AccessKeyId: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken, ExpiresAt: timestamppb.New(c.Expires),
		PeerKey: loc.PeerKey,
	}}); err != nil {
		return fmt.Errorf("grant volumes to the snapshotter: %w", err)
	}
	return nil
}

func (v *volumes) refreshGrant(ctx context.Context, workspace string) error {
	v.mu.Lock()
	var mounts []*mounter
	for _, ms := range v.mounts {
		for _, m := range ms {
			if m.workspace == workspace {
				mounts = append(mounts, m)
			}
		}
	}
	v.mu.Unlock()
	if len(mounts) == 0 {
		return v.grantVolumes(ctx, workspace, "", "")
	}
	for _, m := range mounts {
		key, err := v.mountKey(m.name)
		if err != nil {
			return err
		}
		if err := v.grantVolumes(ctx, workspace, m.container, key); err != nil {
			return err
		}
	}
	return nil
}

func (v *volumes) mountKey(mounter string) (string, error) {
	dir := v.mountKeys(mounter)
	if key, err := readKey(dir); err == nil {
		return key, nil
	}
	key := securerand.Text()
	err := writeCredentials(dir, processCredentials{Version: 1, AccessKeyID: key, SecretAccessKey: key}, true)
	if errors.Is(err, fs.ErrExist) {
		return readKey(dir)
	}
	return key, err
}

func readKey(dir string) (string, error) {
	var c processCredentials
	data, err := os.ReadFile(filepath.Join(dir, "credentials.json")) //nolint:gosec // A fixed name under the state directory and a mounter name the agent built from a validated container id or read back from Docker, whose names hold no separator.
	if err != nil {
		return "", fmt.Errorf("read mount key: %w", err)
	}
	if err := json.Unmarshal(data, &c); err != nil || c.AccessKeyID == "" {
		return "", fmt.Errorf("mount key file %s holds no key", dir)
	}
	return c.AccessKeyID, nil
}

func (v *volumes) warm(c *container, spec *hostproto.StartContainer) {
	mounter, workspace, volumeIDs, err := platformMounts(c.id, spec.GetVolumes())
	if err != nil || mounter == "" {
		return
	}
	if spec.GetVolumeTrace().GetRecord() {
		v.a.goOwned(func(context.Context) { v.trace(c.work, c) }) //nolint:contextcheck // A trace lasts as long as the container's work.
	}
	req := &imagefsproto.WarmVolumesRequest{WorkspaceId: workspace}
	for _, r := range spec.GetVolumeTrace().GetReads() {
		if slices.Contains(volumeIDs, r.GetVolumeId()) {
			req.Reads = append(req.Reads, r)
		}
	}
	if len(req.Reads) == 0 {
		return
	}
	v.a.goOwned(func(ctx context.Context) {
		if v.waitGrant(ctx, workspace) != nil {
			return
		}
		v.rememberPeers(workspace, spec)
		if err := v.grantVolumes(ctx, workspace, "", ""); err != nil {
			c.log.Warn("warming volumes failed", "error", err)
			return
		}
		ctx, cancel := context.WithTimeout(ctx, grantTimeout)
		defer cancel()
		if _, err := v.sources.WarmVolumes(ctx, req); err != nil {
			c.log.Warn("warming volumes failed", "error", err)
		}
	})
}

func (v *volumes) trace(ctx context.Context, c *container) {
	timer := time.NewTimer(volumeTraceWindow)
	defer timer.Stop()
	select {
	case <-c.firstServed:
	case <-timer.C:
	case <-ctx.Done():
		return
	}
	ctx, cancel := context.WithTimeout(ctx, grantTimeout)
	defer cancel()
	reads, err := v.sources.VolumeReads(ctx, &imagefsproto.VolumeReadsRequest{ContainerId: c.id})
	if err != nil {
		c.log.Warn("reading the volume trace failed", "error", err)
		return
	}
	if len(reads.GetReads()) > 0 {
		v.a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_VolumeTrace{VolumeTrace: &hostproto.ContainerVolumeTrace{
			ContainerId: c.id, Reads: reads.GetReads(),
		}}})
	}
}

type bucketLocation struct {
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region"`
	Bucket    string `json:"bucket"`
	PathStyle bool   `json:"path_style"`
	PeerKey   []byte `json:"peer_key,omitempty"`
}

func (v *volumes) location(workspace string) (bucketLocation, error) {
	var loc bucketLocation
	data, err := os.ReadFile(filepath.Join(v.storageDir(workspace), "location.json"))
	if err != nil {
		return loc, fmt.Errorf("read bucket location: %w", err)
	}
	if err := json.Unmarshal(data, &loc); err != nil {
		return loc, fmt.Errorf("decode bucket location: %w", err)
	}
	return loc, nil
}

func (v *volumes) waitGrant(ctx context.Context, workspace string) error {
	v.mu.Lock()
	ch := v.grantChannelLocked(workspace)
	v.mu.Unlock()
	timer := time.NewTimer(grantWait)
	defer timer.Stop()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for storage grant: %w", ctx.Err())
	case <-timer.C:
		return fmt.Errorf("no storage grant for workspace %s arrived within %v", workspace, grantWait)
	}
}

func (v *volumes) mount(ctx context.Context, c *container, spec *hostproto.StartContainer) (string, []mount.Mount, error) {
	specs := spec.GetVolumes()
	if len(specs) == 0 {
		return "", nil, nil
	}
	if v.a.cfg.GeeseFSPath == "" {
		return "", nil, errors.New("this agent has no GeeseFS binary for volume mounts")
	}
	for _, s := range specs {
		if !filepath.IsAbs(s.GetMountPath()) {
			return "", nil, fmt.Errorf("volume mount path %q is not absolute", s.GetMountPath())
		}
	}
	groups := mounterGroups(specs)
	mounters := make([]*mounter, len(groups))
	for n, group := range groups {
		mounters[n] = v.newMounter(mounterName(c.id, n), c.id, group[0].GetVolume().GetWorkspaceId())
	}
	v.mu.Lock()
	v.mounts[c.id] = mounters
	v.mu.Unlock()
	budget := containerResources(spec.GetResources(), v.a.capacity, v.a.topology, pidsLimit, nil)
	budget.Memory += spec.GetResources().GetMountReserveBytes()
	slice := v.a.workloadSlice(c.id)
	if err := v.startSlice(ctx, slice, budget); err != nil {
		return "", nil, err
	}
	image, err := v.a.platformImage(ctx, platformimages.Mount)
	if err != nil {
		return "", nil, err
	}
	dirs := make([][]string, len(groups))
	starts, startCtx := errgroup.WithContext(ctx)
	starts.SetLimit(mounterConcurrency)
	for n, group := range groups {
		starts.Go(func() error {
			var ms mountSpec
			var err error
			if group[0].GetCloudBucket() != nil {
				ms, dirs[n], err = v.bucketSpec(mounters[n].name, group)
			} else {
				v.rememberPeers(group[0].GetVolume().GetWorkspaceId(), spec)
				ms, dirs[n], err = v.volumeSpec(startCtx, c.id, mounters[n].name, group)
			}
			if err != nil {
				return err
			}
			return v.start(startCtx, mounters[n], image, ms)
		})
	}
	if err := starts.Wait(); err != nil {
		return "", nil, err
	}
	binds := make([]mount.Mount, 0, len(specs))
	for n, group := range groups {
		for i, s := range group {
			source, err := v.bind(mounters[n], i, dirs[n][i])
			if err != nil {
				return "", nil, fmt.Errorf("bind the volume at %s: %w; the mount printed: %s", s.GetMountPath(), err, v.a.containerOutput(ctx, mounters[n].name))
			}
			binds = append(binds, mount.Mount{Type: mount.TypeBind, Source: source, Target: s.GetMountPath(), ReadOnly: s.GetReadOnly()})
			if s.GetVolume() != nil {
				dir := filepath.Join(layersource.VolumeLinkDir, s.GetVolume().GetWorkspaceId(), s.GetVolume().GetVolumeId())
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return "", nil, fmt.Errorf("create the volume cache directory: %w", err)
				}
				binds = append(binds, mount.Mount{Type: mount.TypeBind, Source: dir, Target: containerVolumeCache + s.GetMountPath(), ReadOnly: true})
			}
		}
	}
	return slice, binds, nil
}

func (v *volumes) rememberPeers(workspace string, spec *hostproto.StartContainer) {
	v.mu.Lock()
	v.peers[workspace] = spec.GetVolumePeers()
	v.mu.Unlock()
}

func (v *volumes) cacheLibrary(spec *hostproto.StartContainer) ([]mount.Mount, []string) {
	var paths []string
	for _, s := range spec.GetVolumes() {
		if s.GetVolume() != nil {
			paths = append(paths, s.GetMountPath())
		}
	}
	if v.a.cfg.VolumeCacheLib == "" || len(paths) == 0 {
		return nil, nil
	}
	return []mount.Mount{{Type: mount.TypeBind, Source: v.a.cfg.VolumeCacheLib, Target: containerVolumeCacheLib, ReadOnly: true}},
		[]string{"LD_PRELOAD=" + containerVolumeCacheLib, "LAZYCLOUD_VOLUME_CACHE=" + containerVolumeCache, "LAZYCLOUD_VOLUME_PATHS=" + strings.Join(paths, ":")}
}

func (v *volumes) bindsDir() string { return filepath.Join(v.a.cfg.StateDir, "binds") }

// bind binds dir, a directory of m's mount, at binds/<m>/<n> and returns
// that path, which the workload binds. GeeseFS shows an object with a link
// target as a link, and Docker follows links in a bind's source, so dir is
// opened beneath the mount following none, each missing directory made in
// the one opened before it. A read-only mount cannot make the directory of
// a prefix that holds nothing, so that volume shows an empty one.
func (v *volumes) bind(m *mounter, n int, dir string) (string, error) {
	fd, err := unix.Open(m.dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open the mount: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	how := &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	for name := range strings.SplitSeq(dir, "/") {
		if name == "" {
			continue
		}
		next, err := unix.Openat2(fd, name, how)
		if errors.Is(err, unix.ENOENT) {
			err = unix.Mkdirat(fd, name, 0o755)
			if errors.Is(err, unix.EROFS) {
				empty := filepath.Join(v.a.cfg.StateDir, "empty")
				return empty, os.MkdirAll(empty, 0o555) //nolint:wrapcheck // Workloads of any user list it.
			}
			if err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat2(fd, name, how)
			}
		}
		if err != nil {
			return "", fmt.Errorf("open %q beneath the mount: %w", name, err)
		}
		_ = unix.Close(fd)
		fd = next
	}
	tree, err := unix.OpenTree(fd, "", unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_EMPTY_PATH)
	if err != nil {
		return "", fmt.Errorf("clone the directory: %w", err)
	}
	defer func() { _ = unix.Close(tree) }()
	path := filepath.Join(v.bindsDir(), m.name, strconv.Itoa(n))
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", fmt.Errorf("create the bind directory: %w", err)
	}
	if err := unix.MoveMount(tree, "", unix.AT_FDCWD, path, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return "", fmt.Errorf("bind the directory: %w", err)
	}
	return path, nil
}

func unbind(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if err := unix.Unmount(path, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("unmount %s: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return err //nolint:wrapcheck // It names the path.
		}
	}
	return errors.Join(err, os.Remove(dir))
}

func mounterGroups(specs []*hostproto.VolumeMount) [][]*hostproto.VolumeMount {
	type key struct {
		cloud                                          bool
		bucket, region, endpoint, accessKey, secretKey string
		pathStyle                                      bool
	}
	var groups [][]*hostproto.VolumeMount
	index := map[key]int{}
	for _, s := range specs {
		var k key
		if b := s.GetCloudBucket(); b != nil {
			k = key{true, b.GetBucket(), b.GetRegion(), b.GetEndpoint(), b.GetAccessKeyId(), b.GetSecretAccessKey(), b.GetForcePathStyle()}
		}
		n, ok := index[k]
		if !ok {
			n = len(groups)
			index[k] = n
			groups = append(groups, nil)
		}
		groups[n] = append(groups[n], s)
	}
	return groups
}

func platformMounts(container string, specs []*hostproto.VolumeMount) (string, string, []string, error) {
	for n, group := range mounterGroups(specs) {
		if group[0].GetCloudBucket() != nil {
			continue
		}
		workspace := group[0].GetVolume().GetWorkspaceId()
		ids := make([]string, len(group))
		for i, s := range group {
			volume := s.GetVolume()
			if volume == nil {
				return "", "", nil, fmt.Errorf("volume at %s names no source", s.GetMountPath())
			}
			id := volume.GetVolumeId()
			if volume.GetWorkspaceId() != workspace || !isUUID(workspace) || !isUUID(id) || volume.GetPrefix() != "volumes/"+id+"/" {
				return "", "", nil, fmt.Errorf("volume at %s has an invalid location", s.GetMountPath())
			}
			ids[i] = id
		}
		return mounterName(container, n), workspace, ids, nil
	}
	return "", "", nil, nil
}

func (v *volumes) volumeSpec(ctx context.Context, container, mounter string, group []*hostproto.VolumeMount) (mountSpec, []string, error) {
	_, workspace, dirs, err := platformMounts(container, group)
	if err != nil {
		return mountSpec{}, nil, err
	}
	if err := v.waitGrant(ctx, workspace); err != nil {
		return mountSpec{}, nil, err
	}
	loc, err := v.location(workspace)
	if err != nil {
		return mountSpec{}, nil, err
	}
	key, err := v.mountKey(mounter)
	if err != nil {
		return mountSpec{}, nil, err
	}
	if err := v.grantVolumes(ctx, workspace, container, key); err != nil {
		return mountSpec{}, nil, err
	}
	return mountSpec{
		what: "the mount of the workspace's volumes", creds: v.mountKeys(mounter), source: loc.Bucket + ":volumes/",
		endpoint: "http://" + layersource.VolumeEndpoint, region: loc.Region, pathStyle: true,
	}, dirs, nil
}

func (v *volumes) release(ctx context.Context, container string) {
	v.mu.Lock()
	mounts, ok := v.mounts[container]
	delete(v.mounts, container)
	v.mu.Unlock()
	if ok {
		v.stopAll(ctx, mounts, v.a.workloadSlice(container))
	}
}

func (v *volumes) stopAll(ctx context.Context, mounts []*mounter, slices ...string) {
	var stops errgroup.Group
	stops.SetLimit(mounterConcurrency)
	for _, m := range mounts {
		stops.Go(func() error {
			if err := v.stop(ctx, m); err != nil {
				v.a.log.Warn("stopping a volume mount failed", "mount", m.name, "error", err)
			}
			if err := os.RemoveAll(v.mountKeys(m.name)); err != nil {
				v.a.log.Warn("removing a mount's keys failed", "mount", m.name, "error", err)
			}
			if m.workspace != "" {
				ctx, cancel := context.WithTimeout(ctx, grantTimeout)
				defer cancel()
				if _, err := v.sources.ReleaseVolumes(ctx, &imagefsproto.ReleaseVolumesRequest{ContainerId: m.container}); err != nil {
					v.a.log.Warn("releasing a mount's key failed", "mount", m.name, "error", err)
				}
			}
			return nil
		})
	}
	_ = stops.Wait()
	if err := v.stopSlices(ctx, slices...); err != nil {
		v.a.log.Warn("stopping slices failed", "slices", slices, "error", err)
	}
}

// fuseConnections is where the kernel lists FUSE connections, each named
// by its device's minor number.
const fuseConnections = "/sys/fs/fuse/connections"

// fuseConnection is the control directory of the FUSE connection mounted at
// path, with the mount's root held open, or empty when path is no FUSE
// mount. The open root keeps the connection, and its number, until the
// caller closes it: once a lazy unmount released it, the number could be
// another mount's, one of the snapshotter's included, by the time the
// caller aborts it. The root is opened before the mount is read, so a
// mount read is a mount held; nothing mounts at path again.
func fuseConnection(path string) (string, *os.File) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", nil
	}
	root := os.NewFile(uintptr(fd), path)
	device, ok := mountDevice(path)
	major, minor, found := strings.Cut(device, ":")
	connection := filepath.Join(fuseConnections, minor)
	if _, err := os.Stat(connection); !ok || !found || major != "0" || err != nil {
		_ = root.Close()
		return "", nil
	}
	return connection, root
}

func mountDevice(path string) (device string, ok bool) {
	mounts, _ := hostproto.ReadMounts()
	for _, m := range mounts {
		if m.Path == path {
			device, ok = m.Device, true
		}
	}
	return device, ok
}

func mounted(path string) bool {
	_, ok := mountDevice(path)
	return ok
}

func abortConnection(connection string) error {
	f, err := os.OpenFile(filepath.Join(connection, "abort"), os.O_WRONLY, 0) //nolint:gosec // /sys/fs/fuse/connections/<minor> from the kernel's mount table.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the connection's abort: %w", err)
	}
	_, err = f.WriteString("1")
	return errors.Join(err, f.Close())
}

func (v *volumes) start(ctx context.Context, m *mounter, image string, spec mountSpec) error {
	since := time.Now()
	if err := v.runMount(ctx, m, image, spec); err != nil {
		return err
	}
	v.a.goOwned(func(ctx context.Context) { v.watch(ctx, m) })
	timer := time.NewTimer(mountWait)
	defer timer.Stop()
	poll := time.NewTicker(mountPoll)
	defer poll.Stop()
	printed := time.NewTicker(mountOutputPoll)
	defer printed.Stop()
	var failure string
	for failure == "" {
		if mounted(m.dir) && v.markUp(m) {
			return nil
		}
		select {
		case <-poll.C:
		case now := <-printed.C:
			if v.printedSince(ctx, m.name, since, certificateFailure) {
				failure = "cannot verify its store's certificate"
			}
			since = now
		case <-m.exited:
			failure = "exited before it mounted"
		case <-timer.C:
			failure = fmt.Sprintf("did not mount within %v", mountWait)
		case <-ctx.Done():
			return fmt.Errorf("wait for %s: %w", spec.what, ctx.Err())
		}
	}
	output := cmp.Or(v.a.containerOutput(context.WithoutCancel(ctx), m.name), "it printed nothing")
	return fmt.Errorf("%s %s: %s", spec.what, failure, output)
}

func (v *volumes) printedSince(ctx context.Context, name string, since time.Time, text string) bool {
	logs, err := v.a.docker.ContainerLogs(ctx, name, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Since: fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()),
	})
	if err != nil {
		return false
	}
	defer func() { _ = logs.Close() }()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, logs)
	return bytes.Contains(out.Bytes(), []byte(text))
}

type mountSpec struct {
	what, creds              string
	source, endpoint, region string
	pathStyle, readOnly      bool
}

// HostTrustBundle is the CA bundle the host's own TLS uses, found as Go
// finds it on Linux: SSL_CERT_FILE, then the distributions' usual paths.
// Empty means the host has none.
func HostTrustBundle() string {
	for _, path := range []string{
		os.Getenv("SSL_CERT_FILE"),
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/pki/tls/certs/ca-bundle.crt",
		"/etc/ssl/ca-bundle.pem",
		"/etc/pki/tls/cacert.pem",
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
		"/etc/ssl/cert.pem",
	} {
		if path == "" {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() { //nolint:gosec // The operator's SSL_CERT_FILE or a fixed path, only stat'd.
			return path
		}
	}
	return ""
}

func (v *volumes) runMount(ctx context.Context, m *mounter, image string, spec mountSpec) error {
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return fmt.Errorf("create mount directory: %w", err)
	}
	if err := os.Chmod(v.mountDir(), 0o700); err != nil {
		return fmt.Errorf("restrict mount directory: %w", err)
	}
	target := "/mnt/" + filepath.Base(m.dir)
	args := []string{
		"-f", "-o", "allow_other", "--uid", "0", "--gid", "0", "--dir-mode", "0777", "--file-mode", "0666",
		"--fsync-on-close", "--stat-cache-ttl", "1s", "--no-preload-dir",
		"--memory-limit", strconv.Itoa(geesefsMemoryMiB), "--read-ahead", strconv.Itoa(geesefsReadAheadKiB),
		"--read-ahead-large", strconv.Itoa(geesefsReadAheadBigKiB), "--read-ahead-parallel", strconv.Itoa(geesefsReadAheadPartKiB),
		"--large-read-cutoff", strconv.Itoa(geesefsLargeReadCutoffKiB),
	}
	args = append(args, "--endpoint", spec.endpoint)
	if spec.region != "" {
		args = append(args, "--region", spec.region)
	}
	if !spec.pathStyle {
		args = append(args, "--subdomain")
	}
	if spec.readOnly {
		args = append(args, "-o", "ro")
	}
	args = append(args, spec.source, target)
	quoted := make([]string, len(args))
	for n, arg := range args {
		quoted[n] = hostproto.ShellQuote(arg)
	}
	// GeeseFS cannot unmount itself here and leaves a dead mount when it
	// exits, and it exits without storing what it holds once its mount
	// goes. On stop the script has it store everything, which an fsync of
	// the mount's root waits for, then stops it, which ends one that never
	// mounted, and detaches the mount so it exits; after any exit it
	// unmounts what remains.
	script := fmt.Sprintf(`/opt/lazycloud/bin/geesefs %[2]s &
pid=$!
stop() { fsync %[1]s; kill -TERM $pid 2>/dev/null; umount -l %[1]s; }
trap stop TERM INT
wait $pid
while kill -0 $pid 2>/dev/null; do wait $pid; done
umount -l %[1]s 2>/dev/null
exit 1`, target, strings.Join(quoted, " "))
	labels := v.a.hostLabels()
	labels[hostproto.KindLabel] = hostproto.MountKind
	labels[labelContainer] = m.container
	if m.workspace != "" {
		labels[labelWorkspace] = m.workspace
	}
	pids, flushSeconds := int64(mounterPidsLimit), mounterFlushSeconds
	var err error
	m.id, err = v.a.createContainer(ctx, m.name, client.ContainerCreateOptions{
		Name: m.name,
		Config: &containertypes.Config{
			Image:       image,
			Entrypoint:  []string{"/bin/sh", "-c", script},
			StopTimeout: &flushSeconds,
			Env: []string{
				"AWS_SDK_LOAD_CONFIG=1", "AWS_CONFIG_FILE=/creds/config",
				"GOMEMLIMIT=" + strconv.Itoa(geesefsGoMemoryMiB) + "MiB",
			},
			Labels: labels,
		},
		HostConfig: &containertypes.HostConfig{
			NetworkMode: "host",
			UsernsMode:  hostUserNamespace,
			CapAdd:      []string{"SYS_ADMIN"},
			SecurityOpt: []string{"apparmor=unconfined"},
			Resources: containertypes.Resources{
				CgroupParent: v.a.workloadSlice(m.container),
				Devices:      []containertypes.DeviceMapping{{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rwm"}},
				// A swapping GeeseFS stalls every reader of the mount.
				Memory:     hostproto.MounterMemoryBytes,
				MemorySwap: hostproto.MounterMemoryBytes,
				PidsLimit:  &pids,
			},
			Mounts: []mount.Mount{
				{Type: mount.TypeBind, Source: v.a.cfg.GeeseFSPath, Target: "/opt/lazycloud/bin/geesefs", ReadOnly: true},
				{Type: mount.TypeBind, Source: v.a.cfg.TrustBundle, Target: "/etc/ssl/certs/ca-certificates.crt", ReadOnly: true},
				{Type: mount.TypeBind, Source: spec.creds, Target: "/creds", ReadOnly: true},
				{
					Type: mount.TypeBind, Source: v.mountDir(), Target: "/mnt",
					BindOptions: &mount.BindOptions{Propagation: mount.PropagationRShared},
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("create volume mount container: %w", err)
	}
	if err := v.a.startDocker(ctx, m.name, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start volume mount container: %w", err)
	}
	return nil
}

func (v *volumes) watch(ctx context.Context, m *mounter) {
	for {
		err := v.a.waitNotRunning(ctx, m.id)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		v.a.log.Warn("watching a volume mount failed", "mount", m.name, "error", err)
		if !hostproto.Sleep(ctx, time.Second) {
			return
		}
	}
	if !v.markExited(m) {
		return
	}
	output := v.a.containerOutput(ctx, m.name)
	v.a.log.Error("volume mount exited; stopping its container", "mount", m.name, "container", m.container, "output", output)
	if c := v.a.lookup(m.container); c != nil {
		c.fail(ctx, "the volume mount "+m.name+" exited: "+output)
	}
}

func (v *volumes) markUp(m *mounter) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	select {
	case <-m.exited:
		return false
	default:
		m.underVolumesMu.up = true
		return true
	}
}

func (v *volumes) markExited(m *mounter) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	close(m.exited)
	return m.underVolumesMu.up && !m.underVolumesMu.stopping
}

// stop removes m's binds, stops m's container, whose script on SIGTERM
// waits for GeeseFS to store what it holds and then detaches the mount,
// then removes it and its directory, which only goes when nothing is
// mounted on it and it is empty. A container started while the mount
// existed keeps a copy of it in its own mount namespace, which the detach
// does not reach and which keeps GeeseFS serving, so once the mount is
// detached stop ends its FUSE connection. No later mount uses the name, so
// binds or a directory left behind are only logged.
func (v *volumes) stop(ctx context.Context, m *mounter) error {
	v.mu.Lock()
	m.underVolumesMu.stopping = true
	v.mu.Unlock()
	if err := unbind(filepath.Join(v.bindsDir(), m.name)); err != nil {
		v.a.log.Warn("removing a mount's binds failed", "mount", m.name, "error", err)
	}
	connection, root := fuseConnection(m.dir)
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	stopped := make(chan error, 1)
	go func() { stopped <- v.a.stopDocker(ctx, m.name, mounterFlushSeconds) }()
	poll := time.NewTicker(mountPoll)
	defer poll.Stop()
	var err error
	for waiting := true; waiting; {
		select {
		case err = <-stopped:
			waiting = false
		case <-poll.C:
			if connection != "" && !mounted(m.dir) {
				if err := abortConnection(connection); err != nil {
					v.a.log.Warn("ending a detached mount's FUSE connection failed", "mount", m.name, "error", err)
				}
				connection = ""
			}
		}
	}
	if err != nil {
		return err
	}
	if err := v.a.removeContainer(ctx, m.name); err != nil {
		return err
	}
	if err := os.Remove(m.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		v.a.log.Warn("removing a mount directory failed", "mount", m.name, "error", err)
	}
	return nil
}

func (v *volumes) adopt(ctx context.Context, summaries []containertypes.Summary) error {
	live := map[string]*mounter{}
	var dead []*mounter
	for _, s := range summaries {
		if s.Labels[hostproto.KindLabel] != hostproto.MountKind || len(s.Names) == 0 {
			continue
		}
		m := v.newMounter(strings.TrimPrefix(s.Names[0], "/"), s.Labels[labelContainer], s.Labels[labelWorkspace])
		m.id = s.ID
		if c := v.a.lookup(m.container); c != nil && !c.hasExited() && s.State == containertypes.StateRunning && mounted(m.dir) {
			m.underVolumesMu.up = true
			live[m.name] = m
		} else {
			dead = append(dead, m)
		}
	}
	boundNow, boundByEarlierRelease := v.bindsDir(), v.mountDir()
	var lost []string
	for _, s := range summaries {
		id := s.Labels[labelContainer]
		if s.Labels[hostproto.KindLabel] != "" || s.State != containertypes.StateRunning || v.a.lookup(id) == nil {
			continue
		}
	points:
		for _, point := range s.Mounts {
			for _, dir := range []string{boundNow, boundByEarlierRelease} {
				rel, err := filepath.Rel(dir, point.Source)
				if point.Type != mount.TypeBind || err != nil || rel == "." || strings.HasPrefix(rel, "..") {
					continue
				}
				if name, _, _ := strings.Cut(rel, string(filepath.Separator)); live[name] == nil {
					lost = append(lost, id)
					break points
				}
			}
		}
	}
	sliced, err := v.hostSlices(ctx)
	if err != nil {
		return err
	}
	var orphans []string
	v.mu.Lock()
	for _, slice := range sliced {
		container, err := uuid.Parse(strings.TrimSuffix(strings.TrimPrefix(slice, v.a.slicePrefix()), ".slice"))
		if err == nil && v.a.lookup(container.String()) != nil {
			v.mounts[container.String()] = nil
		} else {
			orphans = append(orphans, slice)
		}
	}
	for _, m := range live {
		v.mounts[m.container] = append(v.mounts[m.container], m)
	}
	v.mu.Unlock()
	for _, m := range live {
		v.a.goOwned(func(ctx context.Context) { v.watch(ctx, m) })
	}
	for _, id := range lost {
		if c := v.a.lookup(id); c != nil {
			c.fail(ctx, "a volume mount of this container stopped while the agent was away")
		}
	}
	v.a.goOwned(func(ctx context.Context) { v.stopAll(ctx, dead, orphans...) })
	stopping := map[string]bool{}
	for _, m := range dead {
		stopping[m.name] = true
	}
	for dir, remove := range map[string]func(string) error{v.mountKeys(""): os.RemoveAll, v.bindsDir(): unbind, v.mountDir(): os.Remove} {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("list %s: %w", dir, err)
		}
		for _, entry := range entries {
			if path := filepath.Join(dir, entry.Name()); live[entry.Name()] == nil && !stopping[entry.Name()] {
				if err := remove(path); err != nil {
					v.a.log.Warn("removing what no volume mount uses failed", "path", path, "error", err)
				}
			}
		}
	}
	return nil
}

func (v *volumes) removeAll(ctx context.Context) error {
	sliced, err := v.hostSlices(ctx)
	if err != nil {
		return err
	}
	if err := v.stopSlices(ctx, sliced...); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(v.a.cfg.StateDir, "storage")); err != nil {
		return fmt.Errorf("remove storage keys: %w", err)
	}
	return nil
}

func (v *volumes) adoptGrants() {
	entries, err := os.ReadDir(filepath.Join(v.a.cfg.StateDir, "storage"))
	if err != nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, entry := range entries {
		workspace := entry.Name()
		if !isUUID(workspace) {
			continue
		}
		c, err := v.credentials(workspace)
		if _, statErr := os.Stat(filepath.Join(v.storageDir(workspace), "location.json")); err == nil && statErr == nil && time.Until(c.Expires) > grantMargin {
			v.markGrantedLocked(workspace)
		}
	}
}

func (v *volumes) credentials(workspace string) (aws.Credentials, error) {
	var c processCredentials
	data, err := os.ReadFile(filepath.Join(v.storageDir(workspace), "credentials.json"))
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("read storage credentials: %w", err)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return aws.Credentials{}, fmt.Errorf("decode storage credentials: %w", err)
	}
	expires, err := time.Parse(time.RFC3339, c.Expiration)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("storage credential expiry: %w", err)
	}
	return aws.Credentials{
		AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken, CanExpire: true, Expires: expires,
	}, nil
}

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}
