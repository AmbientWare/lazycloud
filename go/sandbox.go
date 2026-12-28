package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	sandboxReadyTime = 2 * time.Minute
	sandboxPoll      = 500 * time.Millisecond
	connectHold      = 60 * time.Second
)

// Sandboxes yields the sandboxes of an app, or of every app without one,
// newest first.
func Sandboxes(ctx context.Context, app string) iter.Seq2[SandboxInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"sandboxes"}, query: query("app", app)},
		func(page sandboxPage) ([]SandboxInfo, *string) { return page.Sandboxes, page.NextCursor })
}

// GetSandboxStats counts the sandboxes of an app, or of every app without one.
func GetSandboxStats(ctx context.Context, app string) (SandboxStats, error) {
	return ask[SandboxStats](ctx, apiRequest{method: http.MethodGet, path: []string{"sandboxes", "stats"}, query: query("app", app)})
}

// DeleteSnapshot removes a sandbox's snapshot. The platform refuses while a
// sandbox restoring it has not started.
func DeleteSnapshot(ctx context.Context, id string) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"memory-snapshots", id}})
}

// ConnectSandbox waits until a sandbox somebody created is ready: for
// readyTimeout at most, two minutes when it is zero.
func ConnectSandbox(ctx context.Context, id string, readyTimeout time.Duration) (*SandboxInstance, error) {
	limit, err := readyLimit(readyTimeout, 0)
	if err != nil {
		return nil, err
	}
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	ready, err := c.sandboxReady(ctx, id, limit)
	if err != nil {
		return nil, &SandboxConnectionError{ContainerID: id, Err: err}
	}
	return newSandboxInstance(c, ready), nil
}

func readyLimit(chosen, standard time.Duration) (time.Duration, error) {
	limit := cmp.Or(chosen, standard, sandboxReadyTime)
	if limit < 0 {
		return 0, fmt.Errorf("a sandbox's ReadyTimeout must be longer than zero, not %s", limit)
	}
	return limit, nil
}

// SandboxRun is how one sandbox starts; zero values keep the definition's.
type SandboxRun struct {
	// ReleaseID is what it runs, such as what Prepare returned; the working
	// tree when empty.
	ReleaseID string
	// ReadyTimeout bounds the wait for the container.
	ReadyTimeout time.Duration
}

// Prepare uploads the sandbox's image, and its files with SyncLocalDir, and
// returns the id of the release a sandbox starts from. Sandboxes this process
// creates start from that release until it is prepared again.
func (s *Sandbox) Prepare(ctx context.Context) (string, error) {
	c, err := connect(ctx)
	if err != nil {
		return "", err
	}
	return s.release(ctx, c, true)
}

// Create starts a sandbox and waits until it is ready. Outside a container
// the lazycloud CLI prepares it once. When ctx ends first, or it does not
// become ready, it is stopped.
func (s *Sandbox) Create(ctx context.Context, run SandboxRun) (*SandboxInstance, error) {
	limit, err := readyLimit(run.ReadyTimeout, s.options.ReadyTimeout)
	if err != nil {
		return nil, err
	}
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	release := run.ReleaseID
	if release == "" {
		if release, err = s.release(ctx, c, false); err != nil {
			return nil, err
		}
	}
	return s.start(ctx, c, api.CreateInstanceRequest{ReleaseID: &release}, limit)
}

// CreateFromSnapshot starts a sandbox from a snapshot, and waits until it is
// ready: for readyTimeout at most, the definition's when it is zero. It runs
// what the snapshot was taken of.
func (s *Sandbox) CreateFromSnapshot(ctx context.Context, snapshotID string, readyTimeout time.Duration) (*SandboxInstance, error) {
	limit, err := readyLimit(readyTimeout, s.options.ReadyTimeout)
	if err != nil {
		return nil, err
	}
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	return s.start(ctx, c, api.CreateInstanceRequest{SnapshotID: &snapshotID}, limit)
}

func (s *Sandbox) release(ctx context.Context, c platform, again bool) (string, error) {
	if IsLocal() {
		return s.app.workingTree(ctx, c, selector(s.identity()), again)
	}
	return containerWorkload{
		app: s.app, workload: s, image: s.options.Image, databases: s.options.Databases, sync: s.options.SyncLocalDir,
	}.release(ctx, c, again)
}

func (s *Sandbox) start(ctx context.Context, c platform, request api.CreateInstanceRequest, limit time.Duration) (*SandboxInstance, error) {
	started, err := c.createInstance(ctx, request)
	if err != nil {
		return nil, err
	}
	id := started.ID
	ready, err := c.sandboxReady(ctx, id, limit)
	instance := newSandboxInstance(c, ready)
	for _, port := range s.options.Ports {
		if err == nil {
			_, err = instance.ExposePort(ctx, port)
		}
	}
	if err != nil {
		return nil, &SandboxConnectionError{ContainerID: id, Err: err, CleanupError: c.abandonContainer(ctx, id)}
	}
	return instance, nil
}

func (c platform) sandboxReady(ctx context.Context, id string, limit time.Duration) (instance, error) {
	waiting, stop := context.WithTimeout(ctx, limit)
	defer stop()
	for {
		ready, err := fetch[instance](waiting, c, holding(
			apiRequest{method: http.MethodPost, path: []string{"containers", id, "connect"}}, min(connectHold, limit)))
		if err == nil {
			return ready, nil
		}
		if hasCode(err, CodeUnavailable) && pause(waiting, sandboxPoll) == nil {
			continue
		}
		switch {
		case ctx.Err() != nil:
			err = cause(ctx)
		case waiting.Err() != nil:
			err = fmt.Errorf("it took over %s: %w", limit, err)
		case hasCode(err, CodeConflict):
			if stopped, unread := c.container(waiting, id); unread == nil && stopped.ExitMessage != nil && *stopped.ExitMessage != "" {
				err = fmt.Errorf("%w: %s", err, *stopped.ExitMessage)
			}
		}
		return ready, err
	}
}

// SandboxInstance is a running sandbox.
type SandboxInstance struct {
	Container

	ReleaseID string
	// Files reads and writes its files, and Docker talks to its Docker daemon.
	Files  SandboxFiles
	Docker *SandboxDocker
}

func newSandboxInstance(c platform, ready instance) *SandboxInstance {
	id := ready.ID
	s := &SandboxInstance{Container: Container{ID: id, conn: c}, ReleaseID: ready.ReleaseID, Files: SandboxFiles{conn: c, id: id}}
	s.Docker = &SandboxDocker{sandbox: s}
	return s
}

func (s *SandboxInstance) request(method string, path ...string) apiRequest {
	return apiRequest{method: method, path: append([]string{"containers", s.ID}, path...)}
}

// ExposePort makes a port reachable and returns its URL.
func (s *SandboxInstance) ExposePort(ctx context.Context, port int) (string, error) {
	r := s.request(http.MethodPost, "ports")
	r.body = api.ExposePortRequest{Port: port}
	exposed, err := fetch[api.ContainerPort](ctx, s.conn, r)
	return exposed.URL, err
}

// URLs is the URL of each exposed port.
func (s *SandboxInstance) URLs(ctx context.Context) (map[int]string, error) {
	listed, err := fetch[api.ContainerPortList](ctx, s.conn, s.request(http.MethodGet, "ports"))
	if err != nil {
		return nil, err
	}
	urls := make(map[int]string, len(listed.Ports))
	for _, port := range listed.Ports {
		urls[port.Port] = port.URL
	}
	return urls, nil
}

// Network is where the sandbox may connect.
func (s *SandboxInstance) Network(ctx context.Context) (Network, error) {
	return networkOf(fetch[api.NetworkPolicy](ctx, s.conn, s.request(http.MethodGet, "network")))
}

// SetNetwork replaces where the sandbox may connect.
func (s *SandboxInstance) SetNetwork(ctx context.Context, network Network) (Network, error) {
	if network.BlockNetwork && len(network.AllowList) > 0 {
		return Network{}, errors.New("set BlockNetwork or an AllowList, not both")
	}
	r := s.request(http.MethodPut, "network")
	r.body = api.NetworkPolicy{BlockNetwork: network.BlockNetwork, AllowList: network.AllowList}
	return networkOf(fetch[api.NetworkPolicy](ctx, s.conn, r))
}

func networkOf(policy api.NetworkPolicy, err error) (Network, error) {
	return Network{BlockNetwork: policy.BlockNetwork, AllowList: policy.AllowList}, err
}

// SetKeepWarm changes how long the sandbox lives from now without being used,
// in whole seconds rounded up. With KeepWarmAlways it lives until it is
// stopped.
func (s *SandboxInstance) SetKeepWarm(ctx context.Context, keepWarm time.Duration) error {
	seconds, err := idleSeconds("a sandbox's keep warm time", keepWarm)
	if err != nil {
		return err
	}
	r := s.request(http.MethodPut, "keep-warm")
	r.body = api.KeepWarmRequest{KeepWarmSeconds: seconds}
	return s.conn.tell(ctx, r)
}

// Snapshot saves the sandbox's memory and files and returns the snapshot's id,
// for CreateFromSnapshot.
func (s *SandboxInstance) Snapshot(ctx context.Context) (string, error) {
	taken, err := fetch[api.MemorySnapshot](ctx, s.conn, s.request(http.MethodPost, "snapshots"))
	for err == nil && taken.State == api.MemorySnapshotStatePending {
		taken, err = held[api.MemorySnapshot](ctx, s.conn, maxHold, "memory-snapshots", taken.ID)
	}
	if err != nil {
		return "", err
	}
	if taken.State != api.MemorySnapshotStateAvailable {
		return "", unsaved("the snapshot failed", taken.Failure)
	}
	return taken.ID, nil
}

// CreateImage saves the sandbox's files as an image and returns its id.
func (s *SandboxInstance) CreateImage(ctx context.Context) (string, error) {
	image, err := fetch[api.FilesystemImage](ctx, s.conn, s.request(http.MethodPost, "filesystem-images"))
	for err == nil && image.State == api.FilesystemImageStatePublishing {
		image, err = held[api.FilesystemImage](ctx, s.conn, maxHold, "filesystem-images", image.ID)
	}
	if err != nil {
		return "", err
	}
	if image.ImageID == nil {
		return "", unsaved("publishing the filesystem failed", image.Failure)
	}
	return *image.ImageID, nil
}

func unsaved(what string, why *string) error {
	return &APIError{StatusCode: http.StatusConflict, Code: CodeConflict, Message: what + ": " + cmp.Or(valueOr(why, ""), "the platform gave no reason")}
}
