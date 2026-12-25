package lazycloud

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	defaultSandboxDir = "/workspace"
	processHold       = 5 * time.Second
	killWait          = 30 * time.Second
	dockerReadyTime   = 30 * time.Second
	dockerAskTime     = 5 * time.Second
)

// SandboxCommand is a command to run in a sandbox.
type SandboxCommand struct {
	Args []string
	// Dir is where it runs; /workspace when empty.
	Dir string
	Env map[string]string
}

// ProcessInfo is a process of a sandbox: its state and the first 256 KiB of
// each of its outputs, with whether there was more. ExitCode is nil while it
// runs.
type ProcessInfo = api.Process

// SandboxProcess is a command started in a sandbox.
type SandboxProcess struct {
	PID     int
	Command string

	id      string
	sandbox *SandboxInstance
}

// Start runs a command and returns without waiting for it.
func (s *SandboxInstance) Start(ctx context.Context, command SandboxCommand) (*SandboxProcess, error) {
	line := strings.Join(command.Args, " ")
	if len(command.Args) == 0 {
		return nil, &SandboxProcessError{ContainerID: s.ID, Command: "a command", Err: errors.New("it has no Args")}
	}
	if ctx.Err() != nil {
		return nil, cause(ctx)
	}
	request := api.ProcessRequest{Args: command.Args, Cwd: new(defaultSandboxDir)}
	if command.Dir != "" {
		request.Cwd = &command.Dir
	}
	if len(command.Env) > 0 {
		request.Env = &command.Env
	}
	r := s.request(http.MethodPost, "processes")
	r.body = request
	// The answer is awaited after ctx ends too: it names what to kill. A lost
	// one may have started the command, so it is not asked for again.
	started, err := fetch[api.Process](context.WithoutCancel(ctx), s.conn, r)
	if err != nil {
		return nil, &SandboxProcessError{ContainerID: s.ID, Command: line, Err: err}
	}
	process := &SandboxProcess{PID: started.Pid, Command: line, id: started.ProcessId, sandbox: s}
	if ctx.Err() != nil {
		return nil, errors.Join(cause(ctx), process.abandon(ctx))
	}
	return process, nil
}

// Run runs a command and returns it once it exited, whatever its exit code.
// When ctx ends first the command is killed.
func (s *SandboxInstance) Run(ctx context.Context, command SandboxCommand) (ProcessInfo, error) {
	process, err := s.Start(ctx, command)
	if err != nil {
		return ProcessInfo{}, err
	}
	ended, err := process.Wait(ctx)
	if err != nil && ctx.Err() != nil {
		err = errors.Join(err, process.abandon(ctx))
	}
	return ended, err
}

// Processes lists the commands started in the sandbox.
func (s *SandboxInstance) Processes(ctx context.Context) ([]*SandboxProcess, error) {
	listed, err := retry(ctx, s.conn.reads(), func() (api.ProcessList, error) {
		return fetch[api.ProcessList](ctx, s.conn, s.request(http.MethodGet, "processes"))
	})
	if err != nil {
		return nil, err
	}
	processes := make([]*SandboxProcess, len(listed.Processes))
	for n, found := range listed.Processes {
		processes[n] = &SandboxProcess{PID: found.Pid, Command: found.Command, id: found.ProcessId, sandbox: s}
	}
	return processes, nil
}

func (p *SandboxProcess) read(ctx context.Context, hold time.Duration) (ProcessInfo, error) {
	r := holding(p.sandbox.request(http.MethodGet, "processes", p.id), hold)
	info, err := retry(ctx, p.sandbox.conn.reads(), func() (ProcessInfo, error) { return fetch[ProcessInfo](ctx, p.sandbox.conn, r) })
	return info, p.failure(err)
}

func (p *SandboxProcess) failure(err error) error {
	if err == nil {
		return nil
	}
	return &SandboxProcessError{ContainerID: p.sandbox.ID, Command: fmt.Sprintf("process %d (%s)", p.PID, p.Command), Err: err}
}

// Info is the process as it is now. The platform forgets one five minutes
// after it exited.
func (p *SandboxProcess) Info(ctx context.Context) (ProcessInfo, error) { return p.read(ctx, 0) }

// Wait returns the process once it exited. When ctx ends first it keeps
// running.
func (p *SandboxProcess) Wait(ctx context.Context) (ProcessInfo, error) {
	for {
		info, err := p.read(ctx, processHold)
		if err != nil || !info.Running {
			return info, err
		}
	}
}

// Kill ends the process.
func (p *SandboxProcess) Kill(ctx context.Context) error {
	r := p.sandbox.request(http.MethodPost, "processes", p.id, "kill")
	r.body = api.KillRequest{}
	_, err := retry(ctx, p.sandbox.conn.reads(), func() (struct{}, error) { return struct{}{}, p.sandbox.conn.tell(ctx, r) })
	return p.failure(err)
}

// abandon kills the process after ctx ended and waits for it to exit.
func (p *SandboxProcess) abandon(ctx context.Context) error {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), killWait)
	defer stop()
	if err := p.Kill(ctx); err != nil {
		return err
	}
	_, err := p.Wait(ctx)
	return err
}

// Stdout yields what the process writes, line by line, until it exits. The
// platform keeps the first 256 KiB.
func (p *SandboxProcess) Stdout(ctx context.Context) iter.Seq2[string, error] {
	return p.lines(ctx, func(info ProcessInfo) string { return info.Stdout })
}

// Stderr is Stdout for standard error.
func (p *SandboxProcess) Stderr(ctx context.Context) iter.Seq2[string, error] {
	return p.lines(ctx, func(info ProcessInfo) string { return info.Stderr })
}

func (p *SandboxProcess) lines(ctx context.Context, output func(ProcessInfo) string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		yielded := 0
		for {
			info, err := p.read(ctx, 0)
			if err != nil {
				yield("", err)
				return
			}
			written := output(info)
			fresh := written[min(yielded, len(written)):]
			for line := range strings.Lines(fresh) {
				if info.Running && !strings.HasSuffix(line, "\n") {
					break
				}
				yielded += len(line)
				if !yield(line, nil) {
					return
				}
			}
			if !info.Running {
				return
			}
			if err := pause(ctx, sandboxPoll); err != nil {
				yield("", err)
				return
			}
		}
	}
}

// SandboxDocker runs docker in a sandbox that has it. Its commands wait for
// the daemon to be up.
type SandboxDocker struct {
	sandbox *SandboxInstance
	ready   atomic.Bool
}

// Run runs one docker command, such as Args: {"compose", "up", "--detach"},
// and returns it once it exited.
func (d *SandboxDocker) Run(ctx context.Context, command SandboxCommand) (ProcessInfo, error) {
	if err := d.wait(ctx); err != nil {
		return ProcessInfo{}, err
	}
	return d.sandbox.Run(ctx, dockerCommand(command))
}

// Start runs one docker command and returns without waiting for it.
func (d *SandboxDocker) Start(ctx context.Context, command SandboxCommand) (*SandboxProcess, error) {
	if err := d.wait(ctx); err != nil {
		return nil, err
	}
	return d.sandbox.Start(ctx, dockerCommand(command))
}

// Login signs in to a registry, Docker Hub when it is empty.
func (d *SandboxDocker) Login(ctx context.Context, registry, username, password string) (ProcessInfo, error) {
	if err := d.wait(ctx); err != nil {
		return ProcessInfo{}, err
	}
	// The password travels in the environment: arguments show in the
	// sandbox's process list.
	args := []string{"sh", "-c", `printf %s "$DOCKER_PASSWORD" | docker login --username "$1" --password-stdin ${2:+"$2"}`, "sh", username, registry}
	return d.sandbox.Run(ctx, SandboxCommand{Args: args, Env: map[string]string{"DOCKER_PASSWORD": password}})
}

func dockerCommand(command SandboxCommand) SandboxCommand {
	command.Args = append([]string{"docker"}, command.Args...)
	return command
}

func (d *SandboxDocker) wait(ctx context.Context) error {
	if d.ready.Load() {
		return nil
	}
	waiting, stop := context.WithTimeout(ctx, dockerReadyTime)
	defer stop()
	for {
		last := d.ask(waiting)
		if last == nil {
			d.ready.Store(true)
			return nil
		}
		if pause(waiting, sandboxPoll) == nil {
			continue
		}
		if ctx.Err() != nil {
			return cause(ctx)
		}
		return &SandboxProcessError{ContainerID: d.sandbox.ID, Command: "docker", Err: fmt.Errorf("its daemon is not up after %s: %w", dockerReadyTime, last)}
	}
}

func (d *SandboxDocker) ask(ctx context.Context) error {
	ctx, stop := context.WithTimeout(ctx, dockerAskTime)
	defer stop()
	answer, err := d.sandbox.Run(ctx, dockerCommand(SandboxCommand{Args: []string{"info"}}))
	if err == nil && (answer.ExitCode == nil || *answer.ExitCode != 0) {
		err = errors.New(strings.TrimSpace(answer.Stderr + answer.Stdout))
	}
	return err
}
