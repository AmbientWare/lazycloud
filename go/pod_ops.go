package lazycloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
	"uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// Container is a container by its ID: of the workspace it was started in, or
// for one a program names itself, of the workspace the context selects.
type Container struct {
	ID string

	conn platform
}

func (k Container) connect(ctx context.Context) (platform, error) {
	if k.conn != (platform{}) {
		return k.conn, nil
	}
	return connect(ctx)
}

// String is the container's ID.
func (k Container) String() string { return k.ID }

// Info is the container's current state.
func (k Container) Info(ctx context.Context) (ContainerInfo, error) {
	c, err := k.connect(ctx)
	if err != nil {
		return ContainerInfo{}, err
	}
	return c.container(ctx, k.ID)
}

func (c platform) container(ctx context.Context, id string) (ContainerInfo, error) {
	return fetch[ContainerInfo](ctx, c, apiRequest{method: http.MethodGet, path: []string{"containers", id}})
}

// Stop ends the container.
func (k Container) Stop(ctx context.Context) error {
	c, err := k.connect(ctx)
	if err != nil {
		return err
	}
	return c.stopContainer(ctx, k.ID)
}

func (c platform) stopContainer(ctx context.Context, id string) error {
	return c.tell(ctx, apiRequest{method: http.MethodPost, path: []string{"containers", id, "stop"}})
}

func (c platform) abandonContainer(ctx context.Context, id string) error {
	ctx, stop := detached(ctx)
	defer stop()
	_, err := retry(ctx, c.reads(), func() (struct{}, error) { return struct{}{}, c.stopContainer(ctx, id) })
	return err
}

// AttachOptions configures an Attach.
type AttachOptions struct {
	// SyncDir is a local directory copied into the container's working
	// directory and kept up to date until the container stops, except for what
	// its .lazycloudignore lists, a file that is written when it is missing.
	SyncDir string
}

// Attach prints the container's output until it stops, and returns how it
// ended. The output of a function's container is what its calls print.
//
// A first copy of SyncDir that fails is a DirectorySyncError. A later change
// that cannot be copied is told on ErrorOutput and tried again when a file next
// changes, or soon if the failure may pass; it is a DirectorySyncError only if
// it still stands when the container stops.
func (k Container) Attach(ctx context.Context, options AttachOptions) (ContainerInfo, error) {
	c, err := k.connect(ctx)
	if err != nil {
		return ContainerInfo{}, err
	}
	if options.SyncDir == "" {
		return k.attach(ctx, c)
	}
	copied, err := startSync(ctx, SandboxFiles{conn: c, id: k.ID}, options.SyncDir)
	if err != nil {
		return ContainerInfo{}, &DirectorySyncError{ContainerID: k.ID, Directory: options.SyncDir, Err: err}
	}
	syncing, stop := context.WithCancel(ctx)
	defer stop()
	finished := make(chan error, 1)
	go func() { finished <- copied.follow(syncing) }()
	ended, err := k.attach(ctx, c)
	stop()
	if failed := <-finished; err == nil && failed != nil {
		err = &DirectorySyncError{ContainerID: k.ID, Directory: options.SyncDir, Err: failed}
	}
	return ended, err
}

func (k Container) attach(ctx context.Context, c platform) (ContainerInfo, error) {
	found, err := c.container(ctx, k.ID)
	if err != nil {
		return found, err
	}
	output := "output"
	if found.Kind != nil && *found.Kind == KindFunction {
		output = "logs"
	}
	for entry, err := range c.logs(ctx, LogQuery{Follow: true}, "containers", k.ID, output) {
		if err != nil {
			return ContainerInfo{}, err
		}
		if err := printEntry(chosenOutput(ctx, ErrorOutput(ctx)), entry); err != nil {
			return ContainerInfo{}, err
		}
	}
	ended, err := c.container(ctx, k.ID)
	if err == nil && ended.State != ContainerStopped {
		err = fmt.Errorf("the output of container %s ended while it is %s", k.ID, ended.State)
	}
	return ended, err
}

// PodInstance is a container of a pod started apart from its deployment.
type PodInstance struct {
	Container

	ReleaseID string
	URL       string
	// ExpiresAt is when it stops if nothing is connected to it.
	ExpiresAt *time.Time
}

// PodRun is how one container of a pod runs; zero values keep the pod's.
type PodRun struct {
	Command []string
	// KeepWarm is how long it runs without traffic; KeepWarmAlways runs it
	// until it is stopped.
	KeepWarm *time.Duration
	// ReleaseID is what it runs, such as what Prepare returned; the working
	// tree when empty.
	ReleaseID string
}

// Prepare uploads the working tree and returns the id of the release that runs
// it. Containers this process creates run that release until it is prepared
// again.
func (p *Pod) Prepare(ctx context.Context) (string, error) {
	c, err := connect(ctx)
	if err != nil {
		return "", err
	}
	return prepared(p.release(ctx, c, true))
}

func prepared(release uuid.UUID, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return release.String(), nil
}

// Create starts a container of the pod outside its deployment's count.
// Outside a container it runs the working tree, which the lazycloud CLI
// prepares once.
func (p *Pod) Create(ctx context.Context, run PodRun) (*PodInstance, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	release, err := chosenRelease(run.ReleaseID, func() (uuid.UUID, error) { return p.release(ctx, c, false) })
	if err != nil {
		return nil, err
	}
	request := api.CreateInstanceRequest{ReleaseID: &release}
	if len(run.Command) > 0 {
		request.Command = &run.Command
	}
	if run.KeepWarm != nil {
		seconds, err := idleSeconds("PodRun.KeepWarm", *run.KeepWarm)
		if err != nil {
			return nil, err
		}
		request.KeepWarmSeconds = &seconds
	}
	started, err := c.createInstance(ctx, request)
	if err != nil {
		return nil, err
	}
	return &PodInstance{
		Container: Container{ID: started.ID.String(), conn: c}, ReleaseID: started.ReleaseID.String(), URL: valueOr(started.URL, ""), ExpiresAt: started.ExpiresAt,
	}, nil
}

func chosenRelease(id string, prepare func() (uuid.UUID, error)) (uuid.UUID, error) {
	if id == "" {
		return prepare()
	}
	release, err := uuid.Parse(id)
	if err != nil {
		return release, fmt.Errorf("release %q: %w", id, err)
	}
	return release, nil
}

func (p *Pod) release(ctx context.Context, c platform, again bool) (uuid.UUID, error) {
	if p.devbox != nil {
		return uuid.Nil(), fmt.Errorf("devbox %s.%s runs one container: deploy it, then start and stop it with Start and Stop", p.app.name, p.name)
	}
	if IsLocal() {
		return p.app.workingTree(ctx, c, selector(p.identity()), again)
	}
	return containerWorkload{
		app: p.app, workload: p, image: p.options.Image, databases: p.options.Databases, sync: true,
	}.release(ctx, c, again)
}

func (c platform) createInstance(ctx context.Context, request api.CreateInstanceRequest) (instance, error) {
	if ctx.Err() != nil {
		return instance{}, cause(ctx)
	}
	started, err := fetch[instance](context.WithoutCancel(ctx), c, apiRequest{method: http.MethodPost, path: []string{"instances"}, body: request})
	if err == nil && ctx.Err() != nil {
		err = errors.Join(cause(ctx), c.abandonContainer(ctx, started.ID.String()))
	}
	return started, err
}

// Stop ends the deployed pod's containers and keeps its versions.
func (p *Pod) Stop(ctx context.Context) (WorkloadInfo, error) {
	return Workloads{App: p.app.name}.Stop(ctx, p.name)
}

// Start runs the stopped pod again, making version the active one unless it is
// zero.
func (p *Pod) Start(ctx context.Context, version int) (WorkloadInfo, error) {
	reference := p.name
	if version != 0 {
		reference += "-v" + strconv.Itoa(version)
	}
	return Workloads{App: p.app.name}.Start(ctx, reference)
}

// Scale holds the deployed pod at a number of containers until the next Scale.
func (p *Pod) Scale(ctx context.Context, containers int) (WorkloadInfo, error) {
	return Workloads{App: p.app.name}.Scale(ctx, p.name, containers)
}

// Delete removes the deployed pod and every version of it.
func (p *Pod) Delete(ctx context.Context) (WorkloadInfo, error) {
	return Workloads{App: p.app.name}.Delete(ctx, p.name)
}
