package agent

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

const (
	defaultHostDeadline = 30 * time.Minute
	reportGrace         = 30 * time.Second
	maxSnapshots        = 2
	maxSnapshotBytes    = 256 << 30
	maxSnapshotEntries  = 100_000
	readyAttempt        = 5 * time.Second
)

// canCheckpoint reports whether Docker on this host checkpoints and
// restores the agent's containers. The daemon does so only in experimental
// mode; runc also needs CRIU, where runsc saves a sandbox itself.
func canCheckpoint(info system.Info, ociRuntime string) bool {
	if !info.ExperimentalBuild {
		return false
	}
	if ociRuntime == runtimeRunsc {
		return true
	}
	_, err := exec.LookPath("criu")
	return err == nil
}

type restorePoint struct {
	snapshot  string
	dir       string
	automatic bool
	layout    snapshotLayout
	workspace string
}

// snapshotLayout is what a snapshot records of its container's mounts, in a
// file beside the runtime's own: a runtime restores a checkpoint only into a
// container with the mounts it was taken with, and which those are changes
// from one release to the next.
type snapshotLayout struct {
	HostWorkspace bool `json:"host_workspace"`
}

const (
	snapshotLayoutFile    = "lazycloud-layout"
	snapshotWorkspaceFile = "lazycloud-workspace.tar"
	maxSnapshotLayout     = 4 << 10
)

func olderReleaseLayout(spec *hostproto.StartContainer) snapshotLayout {
	return snapshotLayout{HostWorkspace: !rootDiskHoldsWorkspace(spec)}
}

func (c *container) mountLayout(ctx context.Context) (snapshotLayout, error) {
	inspected, err := c.a.docker.ContainerInspect(ctx, c.dockerName(), client.ContainerInspectOptions{})
	if err != nil {
		return snapshotLayout{}, fmt.Errorf("read the container's mounts: %w", err)
	}
	var layout snapshotLayout
	for _, m := range inspected.Container.Mounts {
		layout.HostWorkspace = layout.HostWorkspace || m.Destination == containerWorkspace
	}
	return layout, nil
}

func recordLayout(dir string, layout snapshotLayout) error {
	encoded, err := json.Marshal(layout)
	if err != nil {
		return fmt.Errorf("encode the snapshot's layout: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, snapshotLayoutFile), encoded, 0o600); err != nil {
		return fmt.Errorf("record the snapshot's layout: %w", err)
	}
	return nil
}

func readLayout(dir string, unrecorded snapshotLayout) (snapshotLayout, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return snapshotLayout{}, fmt.Errorf("open the snapshot: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(snapshotLayoutFile)
	if errors.Is(err, os.ErrNotExist) {
		return unrecorded, nil
	}
	if err != nil {
		return snapshotLayout{}, fmt.Errorf("open the snapshot's layout: %w", err)
	}
	defer func() { _ = file.Close() }()
	var layout snapshotLayout
	if err := json.NewDecoder(io.LimitReader(file, maxSnapshotLayout)).Decode(&layout); err != nil {
		return snapshotLayout{}, fmt.Errorf("read the snapshot's layout: %w", err)
	}
	return layout, nil
}

// restoreInto starts the created container id from point. Docker starts
// from a checkpoint only in the container's own checkpoint directory, so
// the unpacked snapshot moves there first; that takes an agent that runs as
// root on the Docker host, as disks already do.
func (c *container) restoreInto(ctx context.Context, id string, point *restorePoint) error {
	if point.workspace != "" {
		if err := c.restoreWorkspace(ctx, id, point.workspace); err != nil {
			return err
		}
	}
	target := filepath.Join(c.a.dockerRoot, "containers", id, "checkpoints", point.snapshot)
	if err := moveDir(point.dir, target); err != nil {
		return err
	}
	if err := markRestore(target, id); err != nil {
		return err
	}
	return c.a.startDocker(ctx, id, client.ContainerStartOptions{CheckpointID: point.snapshot})
}

func (c *container) restoreWorkspace(ctx context.Context, id, archive string) error {
	file, err := os.Open(archive) //nolint:gosec // a path under the agent's own directory
	if err != nil {
		return fmt.Errorf("open the snapshot's workspace: %w", err)
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(archive)
	}()
	if err := os.RemoveAll(c.workspaceDir()); err != nil {
		return fmt.Errorf("clear workspace: %w", err)
	}
	if err := os.MkdirAll(c.workspaceDir(), 0o755); err != nil {
		return fmt.Errorf("create workspace: %w", err)
	}
	if _, err := c.a.docker.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: "/", Content: file}); err != nil {
		return fmt.Errorf("restore the snapshot's workspace: %w", err)
	}
	return nil
}

// restoreMarker is a file the agent adds to a checkpoint before restoring
// it. Docker uploads the checkpoint directory to containerd as one blob
// first and fails when that blob is already stored (moby#42900), as it is on
// the host that took the snapshot and on every later restore there; the
// marker names the restoring container, so each restore's blob is new.
// runsc reads only its own image files.
const restoreMarker = "lazycloud-restore"

func markRestore(dir, container string) error {
	mark := container + " " + strconv.FormatInt(time.Now().UnixNano(), 10) + "\n"
	if err := os.WriteFile(filepath.Join(dir, restoreMarker), []byte(mark), 0o600); err != nil {
		return fmt.Errorf("mark checkpoint: %w", err)
	}
	return nil
}

func moveDir(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("create checkpoint directory: %w", err)
	}
	err := os.Rename(src, dst)
	if !errors.Is(err, syscall.EXDEV) {
		if err != nil {
			return fmt.Errorf("move checkpoint: %w", err)
		}
		return nil
	}
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		return fmt.Errorf("copy checkpoint: %w", err)
	}
	if err := os.RemoveAll(src); err != nil {
		return fmt.Errorf("remove the copied checkpoint: %w", err)
	}
	return nil
}

func (c *container) coldStart(snapshot string, err error) {
	c.log.Warn("restoring a snapshot failed; starting cold", "snapshot_id", snapshot, "error", err)
	c.mu.Lock()
	c.restoreFailed = snapshot
	c.mu.Unlock()
}

func (c *container) prepareRestore(ctx context.Context, spec *hostproto.StartContainer) (*restorePoint, error) {
	restore := spec.GetRestore()
	if restore == nil {
		return nil, nil
	}
	if !c.checkpointable {
		return nil, errors.New("only a checkpointable container restores a snapshot")
	}
	point, err := c.downloadRestore(ctx, restore, olderReleaseLayout(spec))
	if err == nil {
		return point, nil
	}
	if !restore.GetAutomatic() || ctx.Err() != nil {
		return nil, fmt.Errorf("restore snapshot %s: %w", restore.GetSnapshotId(), err)
	}
	c.coldStart(restore.GetSnapshotId(), err)
	return nil, nil
}

func (c *container) downloadRestore(ctx context.Context, restore *hostproto.SnapshotRestore, unrecorded snapshotLayout) (*restorePoint, error) {
	id := restore.GetSnapshotId()
	if !isUUID(id) {
		return nil, fmt.Errorf("snapshot id %q is not a UUID", id)
	}
	want := restore.GetSha256()
	if !hostproto.IsSHA256(want) {
		return nil, fmt.Errorf("snapshot digest %q is not a lowercase SHA-256", want)
	}
	dir, err := filepath.Abs(filepath.Join(c.dir, "checkpoints"))
	if err != nil {
		return nil, fmt.Errorf("checkpoint directory: %w", err)
	}
	target := filepath.Join(dir, id)
	if err := os.RemoveAll(target); err != nil {
		return nil, fmt.Errorf("clear checkpoint directory: %w", err)
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return nil, fmt.Errorf("create checkpoint directory: %w", err)
	}
	if err := fetchVerified(ctx, c.a.http, restore.GetUrl(), want, maxSnapshotBytes, func(body io.Reader) error { return untarDir(body, target) }); err != nil {
		_ = os.RemoveAll(target)
		return nil, fmt.Errorf("download snapshot: %w", err)
	}
	layout, err := readLayout(target, unrecorded)
	if err != nil {
		_ = os.RemoveAll(target)
		return nil, err
	}
	// The workspace leaves the checkpoint, which Docker stores whole again
	// at the restore.
	workspace := filepath.Join(dir, id+"-"+snapshotWorkspaceFile)
	err = os.Rename(filepath.Join(target, snapshotWorkspaceFile), workspace)
	if errors.Is(err, fs.ErrNotExist) {
		workspace = ""
	} else if err != nil {
		_ = os.RemoveAll(target)
		return nil, fmt.Errorf("set the snapshot's workspace aside: %w", err)
	}
	return &restorePoint{snapshot: id, dir: target, automatic: restore.GetAutomatic(), layout: layout, workspace: workspace}, nil
}

func (a *Agent) snapshot(request *hostproto.SnapshotContainer) {
	if !isUUID(request.GetSnapshotId()) {
		a.log.Warn("ignoring a snapshot with an invalid id", "snapshot_id", request.GetSnapshotId())
		return
	}
	key := "snapshot:" + request.GetSnapshotId()
	if !a.claimOperation(key) {
		return
	}
	a.goOwned(func(ctx context.Context) {
		defer a.releaseOperation(key)
		deadline := hostDeadline(request.GetDeadline().AsTime(), request.GetDeadline() != nil)
		work, cancel := context.WithDeadline(ctx, deadline)
		work, span := telemetry.StartIn(work, a.tracer(), request.GetTraceparent(), "agent.snapshot", trace.WithAttributes(
			telemetry.Container(request.GetContainerId()), attribute.String("lazycloud.snapshot_id", request.GetSnapshotId())))
		size, sum, err := a.takeSnapshot(work, request)
		span.SetAttributes(attribute.Int64("lazycloud.bytes", size))
		telemetry.Fail(span, err)
		cancel()
		result := &hostproto.CompleteSnapshotRequest{ContainerId: request.GetContainerId(), SnapshotId: request.GetSnapshotId(), SizeBytes: size, Sha256: sum}
		if err != nil {
			result = &hostproto.CompleteSnapshotRequest{ContainerId: request.GetContainerId(), SnapshotId: request.GetSnapshotId(), Failure: string(reasonOf(err, "the machine could not save the container's snapshot"))}
			a.log.Warn("snapshot failed", "container_id", request.GetContainerId(), "snapshot_id", request.GetSnapshotId(), "error", err)
		} else {
			a.log.Info("snapshot uploaded", "container_id", request.GetContainerId(), "snapshot_id", request.GetSnapshotId(), "bytes", size)
		}
		a.deliver(ctx, deadline, "snapshot", func(ctx context.Context) error {
			_, err := a.payload.CompleteSnapshot(ctx, result)
			return err
		})
	})
}

func hostDeadline(deadline time.Time, set bool) time.Time {
	if !set {
		return time.Now().Add(defaultHostDeadline)
	}
	return deadline
}

func (a *Agent) takeSnapshot(ctx context.Context, request *hostproto.SnapshotContainer) (int64, string, error) {
	c := a.lookup(request.GetContainerId())
	if c == nil || !c.reachable() {
		return 0, "", errors.New("the container does not run on this host")
	}
	select {
	case a.snapshots <- struct{}{}:
		defer func() { <-a.snapshots }()
	case <-ctx.Done():
		return 0, "", fmt.Errorf("wait for a snapshot slot: %w", ctx.Err())
	}
	if probe := request.GetReady(); probe != nil {
		if err := c.waitReady(ctx, probe); err != nil {
			return 0, "", err
		}
	}
	dir, err := filepath.Abs(filepath.Join(a.cfg.StateDir, "snapshots", request.GetSnapshotId()))
	if err != nil {
		return 0, "", fmt.Errorf("snapshot directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, "", fmt.Errorf("create snapshot directory: %w", err)
	}
	id := request.GetSnapshotId()
	defer func() {
		cleanup := context.WithoutCancel(ctx)
		if _, err := a.docker.CheckpointRemove(cleanup, c.dockerName(), client.CheckpointRemoveOptions{CheckpointID: id, CheckpointDir: dir}); err != nil {
			a.log.Debug("removing a checkpoint failed", "error", err)
		}
		if err := os.RemoveAll(dir); err != nil {
			a.log.Warn("removing a snapshot directory failed", "dir", dir, "error", err)
		}
	}()
	layout, err := c.mountLayout(ctx)
	if err != nil {
		return 0, "", err
	}
	err = telemetry.Step(ctx, "agent.checkpoint", func(ctx context.Context) error {
		reattach, err := c.detachForCheckpoint(ctx)
		if err != nil {
			return err
		}
		err = c.saveState(ctx, client.CheckpointCreateOptions{CheckpointID: id, CheckpointDir: dir, Exit: false}, layout)
		return errors.Join(err, reattach())
	})
	if err != nil {
		return 0, "", fmt.Errorf("checkpoint: %w", err)
	}
	if err := recordLayout(filepath.Join(dir, id), layout); err != nil {
		return 0, "", err
	}
	uploadCtx, upload := telemetry.Start(ctx, "agent.snapshot_upload")
	size, sum, err := a.uploadDir(uploadCtx, filepath.Join(dir, id), request.GetUploadUrl())
	telemetry.Fail(upload, err)
	return size, sum, err
}

// saveState checkpoints the container and saves the workspace the host
// holds for it beside the checkpoint, both while the container is paused:
// a runtime restores a checkpoint only beside the files its processes had.
func (c *container) saveState(ctx context.Context, options client.CheckpointCreateOptions, layout snapshotLayout) error {
	if !layout.HostWorkspace {
		return c.a.checkpoint(ctx, c, options)
	}
	if _, err := c.a.docker.ContainerPause(ctx, c.dockerName(), client.ContainerPauseOptions{}); err != nil {
		return fmt.Errorf("pause the container: %w", err)
	}
	err := c.a.checkpoint(ctx, c, options)
	if err == nil {
		err = c.saveWorkspace(ctx, filepath.Join(options.CheckpointDir, options.CheckpointID, snapshotWorkspaceFile))
	}
	if _, resume := c.a.docker.ContainerUnpause(context.WithoutCancel(ctx), c.dockerName(), client.ContainerUnpauseOptions{}); resume != nil {
		err = errors.Join(err, fmt.Errorf("resume the container: %w", resume))
	}
	return err
}

func (c *container) saveWorkspace(ctx context.Context, path string) error {
	copied, err := c.a.docker.CopyFromContainer(ctx, c.dockerName(), client.CopyFromContainerOptions{SourcePath: containerWorkspace})
	if err != nil {
		return fmt.Errorf("read the container's workspace: %w", err)
	}
	defer func() { _ = copied.Content.Close() }()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a path under the agent's own directory
	if err != nil {
		return fmt.Errorf("save the container's workspace: %w", err)
	}
	_, err = io.Copy(file, copied.Content)
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("save the container's workspace: %w", err)
	}
	return nil
}

const detachTimeout = 10 * time.Second

// detachForCheckpoint has the traffic program and the supervisor close their
// sockets to each other and closes the link, since no runtime checkpoints a
// container that holds a host socket. The returned function opens the link
// again; the supervisor reopens its sockets once it reconnects.
func (c *container) detachForCheckpoint(ctx context.Context) (func() error, error) {
	c.mu.Lock()
	if c.away != nil {
		c.mu.Unlock()
		return nil, errors.New("a checkpoint of this container is already in progress")
	}
	l := c.link
	away := &supervisorAway{back: make(chan struct{})}
	c.away = away
	c.mu.Unlock()
	if err := c.a.traffic.apply(ctx); err != nil {
		c.mu.Lock()
		close(away.back)
		c.away = nil
		c.mu.Unlock()
		c.a.traffic.changed()
		return nil, err
	}
	select {
	case <-c.detached:
	default:
	}
	l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Detach{Detach: &hostproto.Detach{}}})
	timer := time.NewTimer(detachTimeout)
	select {
	case <-c.detached:
	case <-timer.C:
		c.log.Warn("the supervisor did not detach before the checkpoint")
	case <-ctx.Done():
	}
	timer.Stop()
	l.pause()
	c.mu.Lock()
	away.linkStopped = true
	c.mu.Unlock()
	c.control.CloseIdleConnections()
	c.ports.CloseIdleConnections()
	return func() error {
		if err := l.resume(c.work); err != nil {
			c.mu.Lock()
			away.err = fmt.Errorf("reopen the supervisor link: %w", err)
			close(away.back)
			c.mu.Unlock()
			c.stop(0)
			return away.err
		}
		return nil
	}, nil
}

type supervisorAway struct {
	back        chan struct{}
	linkStopped bool
	err         error
}

func (c *container) dialer(socket string) traffic.SupervisorDial {
	path := filepath.Join(c.linkDir(), socket)
	return func(ctx context.Context) (net.Conn, error) {
		if err := c.awaitSupervisor(ctx); err != nil {
			return nil, &net.OpError{Op: "dial", Net: "unix", Addr: &net.UnixAddr{Name: path, Net: "unix"}, Err: err}
		}
		return traffic.DialSupervisor(ctx, path)
	}
}

func (c *container) awaitSupervisor(ctx context.Context) error {
	c.mu.Lock()
	away := c.away
	c.mu.Unlock()
	if away == nil {
		return nil
	}
	c.log.Debug("a connection waits for the supervisor to reattach after a checkpoint")
	select {
	case <-away.back:
		return away.err
	case <-c.gone:
		return errors.New("the container exited")
	case <-ctx.Done():
		return fmt.Errorf("wait for the supervisor to reattach: %w", ctx.Err())
	}
}

func (a *Agent) checkpoint(ctx context.Context, c *container, options client.CheckpointCreateOptions) error {
	for attempt := 1; ; attempt++ {
		_, err := a.docker.CheckpointCreate(ctx, c.dockerName(), options)
		if err == nil || attempt == 3 || !strings.Contains(err.Error(), "host socket") {
			return err //nolint:wrapcheck // Wrapped by the caller.
		}
		select {
		case <-ctx.Done():
			return err //nolint:wrapcheck // see above
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (c *container) waitReady(ctx context.Context, probe *hostproto.ReadinessProbe) error {
	timeout := time.Duration(probe.GetTimeoutSeconds()) * time.Second
	if timeout <= 0 {
		timeout = time.Minute
	}
	interval := time.Duration(float64(probe.GetIntervalSeconds()) * float64(time.Second))
	if interval <= 0 {
		interval = time.Second
	}
	path := probe.GetPath()
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	target := fmt.Sprintf("http://127.0.0.1:%d%s", probe.GetPort(), path)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	probeClient := &http.Client{Transport: c.ports, Timeout: readyAttempt}
	var last error
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return fmt.Errorf("readiness probe: %w", err)
		}
		response, err := probeClient.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
			_ = response.Body.Close()
			if response.StatusCode < http.StatusBadRequest {
				return nil
			}
			err = fmt.Errorf("HTTP %d", response.StatusCode)
		}
		last = err
		if !hostproto.Sleep(ctx, interval) {
			return tell(reasonf("the container was not ready within %s", timeout.String()), last)
		}
	}
}

// uploadDir PUTs a tar of dir to url without holding it in memory or on
// disk: a first pass sizes and digests the archive, the second streams it
// with that length, as presigned URLs need, and must produce the same bytes.
func (a *Agent) uploadDir(ctx context.Context, dir, url string) (int64, string, error) {
	first := sha256.New()
	counted := &countingWriter{w: first}
	if err := tarDir(counted, dir); err != nil {
		return 0, "", err
	}
	size, sum := counted.n, hex.EncodeToString(first.Sum(nil))

	reader, writer := io.Pipe()
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, url, reader)
	if err != nil {
		return 0, "", fmt.Errorf("upload URL: %w", err)
	}
	second := sha256.New()
	written := make(chan error, 1)
	go func() {
		err := tarDir(io.MultiWriter(writer, second), dir)
		writer.CloseWithError(err)
		written <- err
	}()
	request.ContentLength = size
	request.Header.Set("Content-Type", "application/x-tar")
	response, err := a.http.Do(request)
	_ = reader.CloseWithError(errors.New("upload ended"))
	writeErr := <-written
	if err != nil {
		return 0, "", fmt.Errorf("upload snapshot: %w", telemetry.RedactURL(err))
	}
	_ = response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return 0, "", fmt.Errorf("upload snapshot: HTTP %d", response.StatusCode)
	}
	if writeErr != nil {
		return 0, "", writeErr
	}
	if hex.EncodeToString(second.Sum(nil)) != sum {
		return 0, "", errors.New("the snapshot changed while it uploaded")
	}
	return size, sum, nil
}

type countingWriter struct {
	w hash.Hash
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func tarDir(w io.Writer, dir string) error {
	archive := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		info, err := entry.Info()
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("%s is neither a directory nor a regular file", name)
		}
		header := &tar.Header{Name: filepath.ToSlash(name), Mode: int64(info.Mode().Perm()), ModTime: info.ModTime().Truncate(time.Second), Format: tar.FormatPAX}
		if info.IsDir() {
			header.Typeflag, header.Name = tar.TypeDir, header.Name+"/"
			return archive.WriteHeader(header)
		}
		header.Typeflag, header.Size = tar.TypeReg, info.Size()
		if err := archive.WriteHeader(header); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		file, err := os.Open(path) //nolint:gosec // a path under the agent's own directory
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		defer func() { _ = file.Close() }()
		_, err = io.CopyN(archive, file, info.Size())
		return err //nolint:wrapcheck // wrapped below
	})
	if err == nil {
		err = archive.Close()
	}
	if err != nil {
		return fmt.Errorf("archive %s: %w", dir, err)
	}
	return nil
}

func untarDir(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open checkpoint directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	archive := tar.NewReader(r)
	var total int64
	for entries := 0; ; entries++ {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read snapshot archive: %w", err)
		}
		if entries >= maxSnapshotEntries {
			return fmt.Errorf("the snapshot archive has more than %d entries", maxSnapshotEntries)
		}
		name := filepath.FromSlash(strings.TrimSuffix(header.Name, "/"))
		if !filepath.IsLocal(name) {
			return fmt.Errorf("snapshot entry %q leaves its directory", header.Name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o700); err != nil {
				return fmt.Errorf("unpack %s: %w", header.Name, err)
			}
			continue
		case tar.TypeReg:
		default:
			return fmt.Errorf("snapshot entry %q is not a regular file", header.Name)
		}
		total += header.Size
		if total > maxSnapshotBytes {
			return fmt.Errorf("the snapshot exceeds %d bytes", int64(maxSnapshotBytes))
		}
		if parent := filepath.Dir(name); parent != "." {
			if err := root.MkdirAll(parent, 0o700); err != nil {
				return fmt.Errorf("unpack %s: %w", header.Name, err)
			}
		}
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, header.FileInfo().Mode().Perm()|0o600)
		if err != nil {
			return fmt.Errorf("unpack %s: %w", header.Name, err)
		}
		_, err = io.CopyN(file, archive, header.Size)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("unpack %s: %w", header.Name, err)
		}
	}
}

func (a *Agent) claimOperation(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, running := a.operations[key]; running {
		return false
	}
	a.operations[key] = struct{}{}
	return true
}

func (a *Agent) releaseOperation(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.operations, key)
}

func (a *Agent) deliver(ctx context.Context, deadline time.Time, what string, report func(context.Context) error) {
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(reportGrace))
	defer cancel()
	deliverOutcome(ctx, ctx, a.log, what, completeCallTimeout, report)
}
