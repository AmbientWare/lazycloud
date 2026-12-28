package lazycloud

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	dockerReadyTime       = 30 * time.Second
	dockerAskTime         = 5 * time.Second
	defaultComposeFile    = "docker-compose.yml"
	dockerPasswordSetting = "DOCKER_PASSWORD"
)

// SandboxDocker runs docker in a sandbox that has it. Its commands wait for
// the daemon to be up, and return once docker exited, whatever its exit code.
type SandboxDocker struct {
	sandbox *SandboxInstance
	ready   atomic.Bool
}

// DockerRun is a container to run in a sandbox.
type DockerRun struct {
	Image   string
	Command []string
	Name    string
	// Detach leaves the container running and returns; the output is its id.
	Detach bool
	// Remove deletes the container once it exited.
	Remove bool
	// Ports maps ports of the sandbox to ports of the container.
	Ports map[string]string
	Env   map[string]string
	// Volumes maps paths or volumes of the sandbox to paths of the container.
	Volumes map[string]string
	// CWD is where docker runs; /workspace when empty.
	CWD string
}

// Run runs a container.
func (d *SandboxDocker) Run(ctx context.Context, run DockerRun) (ProcessInfo, error) {
	args := []string{"run"}
	args = flag(args, "--detach", run.Detach)
	args = flag(args, "--rm", run.Remove)
	if run.Name != "" {
		args = append(args, "--name", run.Name)
	}
	args = pairs(args, "--publish", ":", run.Ports)
	args = pairs(args, "--env", "=", run.Env)
	args = pairs(args, "--volume", ":", run.Volumes)
	args = append(args, run.Image)
	return d.docker(ctx, run.CWD, append(args, run.Command...)...)
}

// DockerBuild is an image to build in a sandbox.
type DockerBuild struct {
	Tag string
	// Context is the directory the build reads; CWD when empty.
	Context    string
	Dockerfile string
	BuildArgs  map[string]string
	// CWD is where docker runs; /workspace when empty.
	CWD string
}

// Build builds an image.
func (d *SandboxDocker) Build(ctx context.Context, build DockerBuild) (ProcessInfo, error) {
	args := []string{"build", "-t", build.Tag}
	if build.Dockerfile != "" {
		args = append(args, "-f", build.Dockerfile)
	}
	args = pairs(args, "--build-arg", "=", build.BuildArgs)
	return d.docker(ctx, build.CWD, append(args, cmp.Or(build.Context, "."))...)
}

// Pull fetches an image.
func (d *SandboxDocker) Pull(ctx context.Context, image string) (ProcessInfo, error) {
	return d.docker(ctx, "", "pull", image)
}

// Push sends an image to its registry.
func (d *SandboxDocker) Push(ctx context.Context, image string) (ProcessInfo, error) {
	return d.docker(ctx, "", "push", image)
}

// Tag gives an image another name.
func (d *SandboxDocker) Tag(ctx context.Context, source, destination string) (ProcessInfo, error) {
	return d.docker(ctx, "", "tag", source, destination)
}

// Ps lists the running containers, or all of them.
func (d *SandboxDocker) Ps(ctx context.Context, all bool) (ProcessInfo, error) {
	return d.docker(ctx, "", flag([]string{"ps"}, "--all", all)...)
}

// Images lists the images.
func (d *SandboxDocker) Images(ctx context.Context) (ProcessInfo, error) {
	return d.docker(ctx, "", "images")
}

// Logs is what a container printed.
func (d *SandboxDocker) Logs(ctx context.Context, container string) (ProcessInfo, error) {
	return d.docker(ctx, "", "logs", container)
}

// Exec runs a command in a running container.
func (d *SandboxDocker) Exec(ctx context.Context, container string, command ...string) (ProcessInfo, error) {
	return d.docker(ctx, "", append([]string{"exec", container}, command...)...)
}

// Stop stops containers.
func (d *SandboxDocker) Stop(ctx context.Context, containers ...string) (ProcessInfo, error) {
	return d.docker(ctx, "", append([]string{"stop"}, containers...)...)
}

// Rm deletes containers; force also deletes running ones.
func (d *SandboxDocker) Rm(ctx context.Context, force bool, containers ...string) (ProcessInfo, error) {
	return d.docker(ctx, "", append(flag([]string{"rm"}, "--force", force), containers...)...)
}

// Rmi deletes images; force also deletes ones in use.
func (d *SandboxDocker) Rmi(ctx context.Context, force bool, images ...string) (ProcessInfo, error) {
	return d.docker(ctx, "", append(flag([]string{"rmi"}, "--force", force), images...)...)
}

// VolumeCreate makes a volume.
func (d *SandboxDocker) VolumeCreate(ctx context.Context, name string) (ProcessInfo, error) {
	return d.docker(ctx, "", "volume", "create", name)
}

// VolumeLs lists the volumes.
func (d *SandboxDocker) VolumeLs(ctx context.Context) (ProcessInfo, error) {
	return d.docker(ctx, "", "volume", "ls")
}

// VolumeRm deletes volumes.
func (d *SandboxDocker) VolumeRm(ctx context.Context, names ...string) (ProcessInfo, error) {
	return d.docker(ctx, "", append([]string{"volume", "rm"}, names...)...)
}

// DockerLogin is an account of a registry.
type DockerLogin struct {
	// Registry is Docker Hub when empty.
	Registry string
	Username string
	// Password is read from the sandbox's own PasswordEnv when empty.
	Password string
	// PasswordEnv is the environment variable that carries the password;
	// DOCKER_PASSWORD when empty.
	PasswordEnv string
}

// Login signs in to a registry.
func (d *SandboxDocker) Login(ctx context.Context, login DockerLogin) (ProcessInfo, error) {
	// The password travels in the environment: arguments show in the
	// sandbox's process list.
	name := cmp.Or(login.PasswordEnv, dockerPasswordSetting)
	command := SandboxCommand{Command: []string{
		"sh", "-c", `printenv "$1" | docker login --username "$2" --password-stdin ${3:+"$3"}`, "sh", name, login.Username, login.Registry,
	}}
	if login.Password != "" {
		command.Env = map[string]string{name: login.Password}
	}
	return d.run(ctx, command)
}

// ComposeStack is what a compose file of a sandbox describes.
type ComposeStack struct {
	// File is the compose file, seen from CWD, where docker runs.
	File string
	CWD  string

	docker *SandboxDocker
}

// Compose is the stack of a compose file, docker-compose.yml when empty, in the
// directory cwd, /workspace when empty. It starts nothing.
func (d *SandboxDocker) Compose(file, cwd string) ComposeStack {
	return ComposeStack{File: cmp.Or(file, defaultComposeFile), CWD: cmp.Or(cwd, defaultSandboxDir), docker: d}
}

// ComposeUp is how a stack starts.
type ComposeUp struct {
	// Attach waits until the services stopped instead of leaving them running.
	Attach bool
	// Build builds the images first.
	Build bool
}

// Up starts the services.
func (s ComposeStack) Up(ctx context.Context, up ComposeUp) (ProcessInfo, error) {
	return s.compose(ctx, flag(flag([]string{"up"}, "--detach", !up.Attach), "--build", up.Build)...)
}

// ComposeDown is what stopping a stack deletes besides its containers.
type ComposeDown struct {
	Volumes       bool
	RemoveOrphans bool
}

// Down stops the services and deletes their containers.
func (s ComposeStack) Down(ctx context.Context, down ComposeDown) (ProcessInfo, error) {
	return s.compose(ctx, flag(flag([]string{"down"}, "--volumes", down.Volumes), "--remove-orphans", down.RemoveOrphans)...)
}

// ComposeLogs selects what a stack printed.
type ComposeLogs struct {
	// Service is one service; all of them when empty.
	Service string
	// Tail is how many of the last lines to start from; all when nil.
	Tail *int
}

func (l ComposeLogs) args(follow bool) []string {
	args := flag([]string{"logs"}, "--follow", follow)
	if l.Tail != nil {
		args = append(args, "--tail", strconv.Itoa(*l.Tail))
	}
	if l.Service != "" {
		args = append(args, l.Service)
	}
	return args
}

// Logs is what the services printed.
func (s ComposeStack) Logs(ctx context.Context, logs ComposeLogs) (ProcessInfo, error) {
	return s.compose(ctx, logs.args(false)...)
}

// FollowLogs starts a process that prints what the services print, until it
// is killed or they stop.
func (s ComposeStack) FollowLogs(ctx context.Context, logs ComposeLogs) (*SandboxProcess, error) {
	if err := s.docker.wait(ctx); err != nil {
		return nil, err
	}
	return s.docker.sandbox.Start(ctx, dockerCommand(s.CWD, s.args(logs.args(true))...))
}

// Ps lists the stack's containers.
func (s ComposeStack) Ps(ctx context.Context) (ProcessInfo, error) { return s.compose(ctx, "ps") }

// ComposeBuild is how a stack's images are built.
type ComposeBuild struct {
	NoCache bool
	// Pull looks for newer base images.
	Pull bool
}

// Build builds the services' images.
func (s ComposeStack) Build(ctx context.Context, build ComposeBuild) (ProcessInfo, error) {
	return s.compose(ctx, flag(flag([]string{"build"}, "--no-cache", build.NoCache), "--pull", build.Pull)...)
}

// Services is the names of the services in the compose file, sorted.
func (s ComposeStack) Services(ctx context.Context) ([]string, error) {
	file := s.File
	if !path.IsAbs(file) {
		file = path.Join(s.CWD, file)
	}
	data, err := s.docker.sandbox.Files.Read(ctx, file)
	if err != nil {
		return nil, err
	}
	var described struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &described); err != nil {
		return nil, &ConfigurationError{Message: fmt.Sprintf("read compose file %s: %v", file, err)}
	}
	return slices.Sorted(maps.Keys(described.Services)), nil
}

func (s ComposeStack) args(args []string) []string {
	return append([]string{"compose", "-f", s.File}, args...)
}

func (s ComposeStack) compose(ctx context.Context, args ...string) (ProcessInfo, error) {
	return s.docker.docker(ctx, s.CWD, s.args(args)...)
}

func flag(args []string, name string, set bool) []string {
	if set {
		return append(args, name)
	}
	return args
}

func pairs(args []string, option, separator string, values map[string]string) []string {
	for _, name := range slices.Sorted(maps.Keys(values)) {
		args = append(args, option, name+separator+values[name])
	}
	return args
}

func dockerCommand(cwd string, args ...string) SandboxCommand {
	return SandboxCommand{Command: append([]string{"docker"}, args...), CWD: cwd}
}

func (d *SandboxDocker) docker(ctx context.Context, cwd string, args ...string) (ProcessInfo, error) {
	return d.run(ctx, dockerCommand(cwd, args...))
}

func (d *SandboxDocker) run(ctx context.Context, command SandboxCommand) (ProcessInfo, error) {
	if err := d.wait(ctx); err != nil {
		return ProcessInfo{}, err
	}
	return d.sandbox.Run(ctx, command)
}

func (d *SandboxDocker) wait(ctx context.Context) error {
	if d.ready.Load() {
		return nil
	}
	waiting, stop := context.WithTimeout(ctx, dockerReadyTime)
	defer stop()
	for {
		problem, err := d.ask(waiting)
		if err != nil {
			return err
		}
		if problem == "" {
			d.ready.Store(true)
			return nil
		}
		if pause(waiting, sandboxPoll) == nil {
			continue
		}
		if ctx.Err() != nil {
			return cause(ctx)
		}
		return &SandboxProcessError{
			ContainerID: d.sandbox.ID, Command: "docker", Err: fmt.Errorf("its daemon is not up after %s: %s", dockerReadyTime, problem),
		}
	}
}

func (d *SandboxDocker) ask(ctx context.Context) (problem string, err error) {
	ctx, stop := context.WithTimeout(ctx, dockerAskTime)
	defer stop()
	answer, err := d.sandbox.Run(ctx, dockerCommand("", "info"))
	switch {
	case err != nil && ctx.Err() != nil:
		return fmt.Sprintf("docker info did not end within %s", dockerAskTime), nil
	case err != nil:
		return "", err
	case answer.ExitCode != nil && *answer.ExitCode == 0:
		return "", nil
	}
	return cmp.Or(strings.TrimSpace(answer.Stderr+answer.Stdout), "docker info failed"), nil
}
