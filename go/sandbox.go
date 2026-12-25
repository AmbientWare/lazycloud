package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	sandboxReadyTime = 2 * time.Minute
	sandboxPoll      = 500 * time.Millisecond
	connectHold      = 60 * time.Second
	publishTime      = 15 * time.Minute
)

// What the platform says about sandboxes.
type (
	SandboxInfo  = api.Sandbox
	SandboxStats = api.SandboxStats
)

// Sandboxes yields the sandboxes of an app, or of every app without one,
// newest first.
func Sandboxes(ctx context.Context, app string) iter.Seq2[SandboxInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"sandboxes"}, query: query("app", app)},
		func(page api.SandboxPage) ([]SandboxInfo, *string) { return page.Sandboxes, page.NextCursor })
}

// GetSandboxStats counts the sandboxes of an app, or of every app without one.
func GetSandboxStats(ctx context.Context, app string) (SandboxStats, error) {
	return ask[SandboxStats](ctx, apiRequest{method: http.MethodGet, path: []string{"sandboxes", "stats"}, query: query("app", app)})
}

// DeleteMemorySnapshot removes a snapshot. The platform refuses while a
// sandbox restoring it has not started.
func DeleteMemorySnapshot(ctx context.Context, id string) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"memory-snapshots", id}})
}

// ConnectSandbox waits until a sandbox somebody created is ready.
func ConnectSandbox(ctx context.Context, id string) (*SandboxInstance, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	ready, err := c.sandboxReady(ctx, id, sandboxReadyTime)
	if err != nil {
		return nil, &SandboxConnectionError{ContainerID: id, Err: err}
	}
	return newSandboxInstance(c, ready), nil
}

// Create starts a sandbox and waits until it is ready. Outside a container
// the lazycloud CLI prepares it. When ctx ends first, or it does not become
// ready, it is stopped.
func (s *Sandbox) Create(ctx context.Context) (*SandboxInstance, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	release, err := s.release(ctx, c)
	if err != nil {
		return nil, err
	}
	return s.start(ctx, c, api.CreateInstanceRequest{ReleaseId: &release})
}

// CreateFromSnapshot starts a sandbox from a memory snapshot. It runs what
// the snapshot was taken of.
func (s *Sandbox) CreateFromSnapshot(ctx context.Context, snapshotID string) (*SandboxInstance, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	snapshot, err := uuid.Parse(snapshotID)
	if err != nil {
		return nil, fmt.Errorf("memory snapshot %q: %w", snapshotID, err)
	}
	return s.start(ctx, c, api.CreateInstanceRequest{SnapshotId: &snapshot})
}

func (s *Sandbox) release(ctx context.Context, c platform) (uuid.UUID, error) {
	if IsLocal() {
		return s.app.workingTree(ctx, c, s.name)
	}
	return containerWorkload{
		app: s.app.name, name: s.name, spec: s.workloadSpec, image: s.options.Image, databases: s.options.Databases, sync: s.options.SyncLocalDir,
	}.release(ctx, c)
}

func (s *Sandbox) start(ctx context.Context, c platform, request api.CreateInstanceRequest) (*SandboxInstance, error) {
	started, err := c.createInstance(ctx, request)
	if err != nil {
		return nil, err
	}
	id := started.Id.String()
	ready, err := c.sandboxReady(ctx, id, cmp.Or(s.options.ReadyTimeout, sandboxReadyTime))
	instance := newSandboxInstance(c, ready)
	for _, port := range s.options.Ports {
		if err == nil {
			_, err = instance.ExposePort(ctx, port)
		}
	}
	if err != nil {
		return nil, &SandboxConnectionError{ContainerID: id, Err: err, Cleanup: c.abandonContainer(ctx, id)}
	}
	return instance, nil
}

// sandboxReady asks until the container is ready, has stopped or has taken
// longer than limit.
func (c platform) sandboxReady(ctx context.Context, id string, limit time.Duration) (api.Instance, error) {
	waiting, stop := context.WithTimeout(ctx, limit)
	defer stop()
	for {
		ready, err := fetch[api.Instance](waiting, c, holding(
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

	conn platform
}

func newSandboxInstance(c platform, ready api.Instance) *SandboxInstance {
	id := ready.Id.String()
	s := &SandboxInstance{Container: Container{ID: id}, ReleaseID: ready.ReleaseId.String(), conn: c, Files: SandboxFiles{conn: c, id: id}}
	s.Docker = &SandboxDocker{sandbox: s}
	return s
}

func (s *SandboxInstance) request(method string, path ...string) apiRequest {
	return apiRequest{method: method, path: append([]string{"containers", s.ID}, path...)}
}

// Terminate stops the sandbox.
func (s *SandboxInstance) Terminate(ctx context.Context) error {
	return s.conn.stopContainer(ctx, s.ID)
}

// ExposePort makes a port reachable and returns its URL.
func (s *SandboxInstance) ExposePort(ctx context.Context, port int) (string, error) {
	r := s.request(http.MethodPost, "ports")
	r.body = api.ExposePortRequest{Port: port}
	exposed, err := fetch[api.ContainerPort](ctx, s.conn, r)
	return exposed.Url, err
}

// URLs is the URL of each exposed port.
func (s *SandboxInstance) URLs(ctx context.Context) (map[int]string, error) {
	listed, err := fetch[api.ContainerPortList](ctx, s.conn, s.request(http.MethodGet, "ports"))
	if err != nil {
		return nil, err
	}
	urls := make(map[int]string, len(listed.Ports))
	for _, port := range listed.Ports {
		urls[port.Port] = port.Url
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
	r.body = api.NetworkPolicy{BlockNetwork: network.BlockNetwork, AllowList: slices.Concat([]string{}, network.AllowList)}
	return networkOf(fetch[api.NetworkPolicy](ctx, s.conn, r))
}

func networkOf(policy api.NetworkPolicy, err error) (Network, error) {
	return Network{BlockNetwork: policy.BlockNetwork, AllowList: policy.AllowList}, err
}

// SetTTL changes how long the sandbox lives from now, in whole seconds.
func (s *SandboxInstance) SetTTL(ctx context.Context, ttl time.Duration) error {
	r := s.request(http.MethodPut, "ttl")
	r.body = api.TtlRequest{Ttl: int(ttl / time.Second)}
	return s.conn.tell(ctx, r)
}

// SnapshotMemory saves the sandbox's memory and files and returns the
// snapshot's id, for CreateFromSnapshot.
func (s *SandboxInstance) SnapshotMemory(ctx context.Context) (string, error) {
	r := s.request(http.MethodPost, "snapshots")
	r.hold = publishTime
	taken, err := fetch[api.MemorySnapshot](ctx, s.conn, r)
	if err == nil && taken.Failure != nil && *taken.Failure != "" {
		err = fmt.Errorf("snapshot the memory of sandbox %s: %s", s.ID, *taken.Failure)
	}
	if err != nil {
		return "", err
	}
	return taken.Id.String(), nil
}

// CreateImage saves the sandbox's files as an image and returns its id.
func (s *SandboxInstance) CreateImage(ctx context.Context) (string, error) {
	r := s.request(http.MethodPost, "filesystem-images")
	r.hold = publishTime
	image, err := fetch[api.FilesystemImage](ctx, s.conn, r)
	return image.ImageId, err
}
