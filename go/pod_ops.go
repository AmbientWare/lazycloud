package lazycloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const stopWait = 30 * time.Second

// ContainerInfo is a container as the platform describes it.
type ContainerInfo = api.Container

// Container is a container of the workspace, by its ID.
type Container struct{ ID string }

// Info is the container's current state.
func (k Container) Info(ctx context.Context) (ContainerInfo, error) {
	return ask[ContainerInfo](ctx, apiRequest{method: http.MethodGet, path: []string{"containers", k.ID}})
}

// Terminate stops the container.
func (k Container) Terminate(ctx context.Context) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return c.stopContainer(ctx, k.ID)
}

func (c platform) stopContainer(ctx context.Context, id string) error {
	return c.tell(ctx, apiRequest{method: http.MethodPost, path: []string{"containers", id, "stop"}})
}

// abandonContainer stops a container nobody was given, also when ctx ended.
func (c platform) abandonContainer(ctx context.Context, id string) error {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), stopWait)
	defer stop()
	_, err := retry(ctx, c.reads(), func() (struct{}, error) { return struct{}{}, c.stopContainer(ctx, id) })
	return err
}

// Attach prints the container's output until it stops, and returns how it
// ended.
func (k Container) Attach(ctx context.Context) (ContainerInfo, error) {
	c, err := connect(ctx)
	if err != nil {
		return ContainerInfo{}, err
	}
	for entry, err := range c.logs(ctx, LogQuery{Follow: true}, "containers", k.ID, "output") {
		if err != nil {
			return ContainerInfo{}, err
		}
		if err := printEntry(chosenOutput(ctx, ErrorOutput(ctx)), entry); err != nil {
			return ContainerInfo{}, err
		}
	}
	ended, err := k.Info(ctx)
	if err == nil && ended.State != api.ContainerStateStopped {
		err = fmt.Errorf("the output of container %s ended while it is %s", k.ID, ended.State)
	}
	return ended, err
}

// AttachSync is Attach that also copies a local directory into the container's
// working directory and keeps it up to date until the container stops. It
// skips what .lazycloudignore lists and writes that file when it is missing. A
// copy that fails is a DirectorySyncError.
func (k Container) AttachSync(ctx context.Context, directory string) (ContainerInfo, error) {
	c, err := connect(ctx)
	if err != nil {
		return ContainerInfo{}, err
	}
	syncing, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	copied := directorySync{files: SandboxFiles{conn: c, id: k.ID}, directory: directory}
	finished := make(chan error, 1)
	go func() {
		err := copied.run(syncing)
		stop(err)
		finished <- err
	}()
	ended, err := k.Attach(syncing)
	stop(nil)
	if failed := <-finished; failed != nil {
		return ended, &DirectorySyncError{ContainerID: k.ID, Directory: directory, Err: failed}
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
	// Lifetime is how long it runs without traffic.
	Lifetime *time.Duration
}

// Create starts a container of the pod outside its deployment's count.
// Outside a container it runs the working tree, which the lazycloud CLI
// prepares.
func (p *Pod) Create(ctx context.Context, run PodRun) (*PodInstance, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	release, err := p.release(ctx, c)
	if err != nil {
		return nil, err
	}
	request := api.CreateInstanceRequest{ReleaseID: &release}
	if len(run.Command) > 0 {
		request.Command = &run.Command
	}
	lifetime := run.Lifetime
	if lifetime == nil {
		lifetime = p.options.KeepWarm
	}
	if lifetime != nil {
		request.TimeoutSeconds = new(int(*lifetime / time.Second))
	}
	started, err := c.createInstance(ctx, request)
	if err != nil {
		return nil, err
	}
	return &PodInstance{
		Container: Container{ID: started.ID.String()}, ReleaseID: started.ReleaseID.String(), URL: text(started.URL), ExpiresAt: started.ExpiresAt,
	}, nil
}

// Run is Create with another command.
func (p *Pod) Run(ctx context.Context, command ...string) (*PodInstance, error) {
	return p.Create(ctx, PodRun{Command: command})
}

func (p *Pod) release(ctx context.Context, c platform) (uuid.UUID, error) {
	if p.devbox != nil {
		// The platform refuses this too, but only once the image is built.
		return uuid.Nil, fmt.Errorf("devbox %s.%s runs one container: deploy it, then start and stop it with Resume and Pause", p.app.name, p.name)
	}
	if IsLocal() {
		return p.app.workingTree(ctx, c, selector(p.identity()))
	}
	return containerWorkload{
		app: p.app, workload: p, image: p.options.Image, databases: p.options.Databases, sync: true,
	}.release(ctx, c)
}

// createInstance starts a container. Its answer is awaited after ctx ends
// too, because it names what to stop then.
func (c platform) createInstance(ctx context.Context, request api.CreateInstanceRequest) (api.Instance, error) {
	if ctx.Err() != nil {
		return api.Instance{}, cause(ctx)
	}
	started, err := fetch[api.Instance](context.WithoutCancel(ctx), c, apiRequest{method: http.MethodPost, path: []string{"instances"}, body: request})
	if err == nil && ctx.Err() != nil {
		err = errors.Join(cause(ctx), c.abandonContainer(ctx, started.ID.String()))
	}
	return started, err
}

// Pause stops the deployed pod.
func (p *Pod) Pause(ctx context.Context) (WorkloadInfo, error) {
	return Deployments{App: p.app.name}.Stop(ctx, p.name)
}

// Resume starts the deployed pod again, making version the active one unless
// it is zero.
func (p *Pod) Resume(ctx context.Context, version int) (WorkloadInfo, error) {
	reference := p.name
	if version != 0 {
		reference += "-v" + strconv.Itoa(version)
	}
	return Deployments{App: p.app.name}.Start(ctx, reference)
}

// Scale holds the deployed pod at a number of containers until the next Scale.
func (p *Pod) Scale(ctx context.Context, containers int) (WorkloadInfo, error) {
	return Deployments{App: p.app.name}.Scale(ctx, p.name, containers)
}

// Delete removes the deployed pod and every version of it.
func (p *Pod) Delete(ctx context.Context) (WorkloadInfo, error) {
	return Deployments{App: p.app.name}.Delete(ctx, p.name)
}
