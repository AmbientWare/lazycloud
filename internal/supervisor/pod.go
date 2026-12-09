package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	readinessInterval       = 100 * time.Millisecond
	readinessTimeout        = 2 * time.Second
	minCommandProbeInterval = time.Second
)

// CommandExitedError reports that a pod's command ended on its own. The
// supervisor sent CommandExited and exits with Code.
type CommandExitedError struct {
	Code int
}

func (e *CommandExitedError) Error() string {
	return fmt.Sprintf("the pod command exited with code %d", e.Code)
}

func (s *Supervisor) runPod(ctx context.Context, pod *hostproto.PodProcess, client hostproto.ContainerLinkClient) error {
	if len(pod.GetCommand()) == 0 {
		s.podReady()
		select {
		case <-ctx.Done():
			return fmt.Errorf("idle pod: %w", ctx.Err())
		case <-s.drain:
			return nil
		}
	}
	stop, err := podStopSignal(pod.GetStopSignal())
	if err != nil {
		return s.podStartFailed(err)
	}
	if health := pod.GetHealth(); health.GetFailures() > 0 && health.GetIntervalSeconds() <= 0 {
		return s.podStartFailed(errors.New("a health check that counts failures needs an interval"))
	}
	var node *databaseNode
	if commands := pod.GetDatabaseNode(); commands != nil {
		if len(commands.GetStatus()) == 0 || len(commands.GetApply()) == 0 {
			return s.podStartFailed(errors.New("a database node needs a status and an apply command"))
		}
		node = newDatabaseNode(s, pod, client)
		pollCtx, stopPoll := context.WithCancel(ctx)
		var polling sync.WaitGroup
		polling.Go(func() { node.poll(pollCtx) })
		defer func() {
			stopPoll()
			polling.Wait()
		}()
		for node.current() == nil {
			select {
			case <-ctx.Done():
				return fmt.Errorf("wait for the database node's directive: %w", ctx.Err())
			case <-s.drain:
				return nil
			case <-node.directed:
			}
		}
	}
	rebuild := false
	for {
		var directive *hostproto.DatabaseNodeDirective
		if node != nil {
			directive = node.current()
		}
		next, err := s.runPodCommand(ctx, pod, stop, node, directive, rebuild)
		switch next {
		case podEnded:
			return err
		case podRunsAgain:
			rebuild = false
		case podAsksToRebuild:
			answered := false
			if rebuild, answered = node.awaitRebuild(ctx, s.drain, directive); !answered {
				if ctx.Err() != nil {
					return fmt.Errorf("wait for the server to let the database node rebuild: %w", ctx.Err())
				}
				return nil
			}
		}
	}
}

type podNext int

const (
	podEnded podNext = iota
	podRunsAgain
	podAsksToRebuild
)

type podCommand struct {
	leader    *groupLeader
	exited    chan uint8
	stopWatch context.CancelFunc
	finish    func()
}

func (s *Supervisor) startPodCommand(ctx context.Context, pod *hostproto.PodProcess, env []string, stdin io.Reader) (*podCommand, error) {
	command := pod.GetCommand()
	out := &slot{sup: s, buf: make([]byte, readChunk)}
	var pipes []*outputPipe
	var writers []*os.File
	closeAll := func() {
		for _, w := range writers {
			_ = w.Close()
		}
		for _, p := range pipes {
			_ = p.file.Close()
		}
	}
	for _, stream := range []hostproto.LogStream{hostproto.LogStream_LOG_STREAM_STDOUT, hostproto.LogStream_LOG_STREAM_STDERR} {
		r, w, err := os.Pipe()
		if err != nil {
			closeAll()
			return nil, s.podStartFailed(fmt.Errorf("create output pipe: %w", err))
		}
		writers = append(writers, w)
		pipe, err := newOutputPipe(r, stream)
		if err != nil {
			_ = r.Close()
			closeAll()
			return nil, s.podStartFailed(err)
		}
		pipes = append(pipes, pipe)
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = pod.GetWorkingDirectory()
	cmd.Env, cmd.Stdin = env, stdin
	cmd.Stdout, cmd.Stderr = writers[0], writers[1]
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err := s.children.start(cmd)
	for _, w := range writers {
		_ = w.Close()
	}
	writers = nil
	if err != nil {
		closeAll()
		return nil, s.podStartFailed(fmt.Errorf("start %q: %w", command[0], err))
	}
	s.log.Info("pod command started", "command", command[0], "pid", cmd.Process.Pid)
	leader := &groupLeader{pid: cmd.Process.Pid}

	var readers sync.WaitGroup
	for _, pipe := range pipes {
		readers.Go(func() { out.readOutput(ctx, pipe) })
	}
	exited := make(chan uint8, 1)
	var waiter sync.WaitGroup
	waiter.Go(func() { exited <- exitCode(s.children.wait(cmd, leader.markExited)) })

	watchCtx, stopWatch := context.WithCancel(ctx)
	var watch sync.WaitGroup
	watch.Go(func() { s.watchPod(watchCtx, pod) })
	return &podCommand{leader: leader, exited: exited, stopWatch: stopWatch, finish: func() {
		stopWatch()
		watch.Wait()
		waiter.Wait()
		s.finishPodOutput(out, pipes, &readers)
	}}, nil
}

func (c *podCommand) stopWithin(stop unix.Signal, grace time.Duration) uint8 {
	c.leader.signalGroup(stop)
	kill := time.AfterFunc(grace, func() { c.leader.signalGroup(unix.SIGKILL) })
	defer kill.Stop()
	return <-c.exited
}

func podStopGrace(pod *hostproto.PodProcess) time.Duration {
	if seconds := pod.GetStopGraceSeconds(); seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return killGrace
}

func (s *Supervisor) runPodCommand(ctx context.Context, pod *hostproto.PodProcess, stop unix.Signal, node *databaseNode, directive *hostproto.DatabaseNodeDirective, rebuild bool) (podNext, error) {
	env, stdin := containerEnvironment(), io.Reader(nil)
	if node != nil {
		env, stdin = databaseEnvironment(directive, rebuild), databaseSecrets(directive)
	}
	run, err := s.startPodCommand(ctx, pod, env, stdin)
	if err != nil {
		return podEnded, err
	}
	manageCtx, stopManage := context.WithCancel(ctx)
	restarts := make(chan struct{}, 1)
	var managing sync.WaitGroup
	if node != nil {
		managing.Go(func() { node.manage(manageCtx, directive, restarts) })
	}
	finish := func() {
		stopManage()
		managing.Wait()
		run.finish()
	}

	select {
	case code := <-run.exited:
		finish()
		if node != nil && !rebuild && code == databaseRebuildExit && ctx.Err() == nil && !s.isDraining() {
			s.log.Info("pod command asks to rebuild its data")
			return podAsksToRebuild, nil
		}
		s.log.Info("pod command exited", "code", code)
		s.out.push(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_CommandExited{
			CommandExited: &hostproto.CommandExited{ExitCode: int32(code)},
		}})
		return podEnded, &CommandExitedError{Code: int(code)}
	case <-restarts:
		run.stopWatch()
		node.observe(engineState{}, nil, nil)
		code := run.stopWithin(stop, podStopGrace(pod))
		finish()
		s.log.Info("pod command stopped to run again as its directive asks", "code", code)
		switch {
		case ctx.Err() != nil:
			return podEnded, fmt.Errorf("pod command: %w", ctx.Err())
		case s.isDraining():
			return podEnded, nil
		}
		return podRunsAgain, nil
	case <-s.drain:
		run.stopWatch()
		stopManage()
		run.leader.signalGroup(stop)
		code := <-run.exited
		finish()
		s.log.Info("pod command stopped", "code", code)
		return podEnded, nil
	case <-ctx.Done():
		run.stopWithin(stop, podStopGrace(pod))
		finish()
		return podEnded, fmt.Errorf("pod command: %w", ctx.Err())
	}
}

func podStopSignal(name string) (unix.Signal, error) {
	switch name {
	case "", "TERM":
		return unix.SIGTERM, nil
	case "INT":
		return unix.SIGINT, nil
	case "QUIT":
		return unix.SIGQUIT, nil
	case "HUP":
		return unix.SIGHUP, nil
	case "USR1":
		return unix.SIGUSR1, nil
	case "USR2":
		return unix.SIGUSR2, nil
	default:
		return 0, fmt.Errorf("stop signal %q is not one of TERM, INT, QUIT, HUP, USR1 and USR2", name)
	}
}

func (s *Supervisor) podStartFailed(err error) error {
	s.loadFailed(&hostproto.RunnerError{Type: "CommandStartError", Message: err.Error()})
	return ErrLoadFailed
}

func (s *Supervisor) finishPodOutput(out *slot, pipes []*outputPipe, readers *sync.WaitGroup) {
	drained := make(chan struct{})
	go func() {
		readers.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(outputDrainGrace):
		for _, p := range pipes {
			_ = p.file.Close()
		}
		<-drained
	}
	out.outMu.Lock()
	for _, p := range pipes {
		out.emitLocked(p, nil, true)
	}
	out.outMu.Unlock()
	for _, p := range pipes {
		_ = p.file.Close()
	}
}

func (s *Supervisor) podReady() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready {
		return
	}
	s.ready = true
	s.log.Info("pod ready")
	s.out.push(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Ready{Ready: &hostproto.SlotsReady{}}})
}

func (s *Supervisor) watchPod(ctx context.Context, pod *hostproto.PodProcess) {
	check := s.podCheck(pod)
	if check == nil {
		if ctx.Err() == nil {
			s.podReady()
		}
		return
	}
	health := pod.GetHealth()
	passes := func(timeout time.Duration) bool {
		attempt, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return check(attempt)
	}
	interval := time.Duration(health.GetIntervalSeconds()) * time.Second
	starting := readinessInterval
	if len(health.GetCommand()) > 0 {
		starting = max(interval, minCommandProbeInterval)
	}
	ticker := time.NewTicker(starting)
	defer ticker.Stop()
	for !passes(readinessTimeout) {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
	if ctx.Err() != nil {
		return
	}
	s.podReady()
	limit := health.GetFailures()
	if limit <= 0 {
		return
	}
	ticker.Reset(interval)
	failed := int32(0)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		switch ok := passes(max(interval, readinessTimeout)); {
		case ctx.Err() != nil:
			return
		case ok:
			failed = 0
		default:
			failed++
			if failed == limit {
				s.log.Error("pod health check failed", "failures", failed)
				s.out.push(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Unhealthy{Unhealthy: &hostproto.Unhealthy{
					Message: fmt.Sprintf("the health check failed %d times in a row", failed),
				}}})
			}
		}
	}
}

func (s *Supervisor) podCheck(pod *hostproto.PodProcess) func(context.Context) bool {
	switch health, ports := pod.GetHealth(), pod.GetPorts(); {
	case len(health.GetCommand()) > 0:
		command := health.GetCommand()
		return func(ctx context.Context) bool {
			cmd := exec.Command(command[0], command[1:]...)
			cmd.Dir = pod.GetWorkingDirectory()
			cmd.Env = containerEnvironment()
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := s.children.start(cmd); err != nil {
				return false
			}
			leader := &groupLeader{pid: cmd.Process.Pid}
			release := context.AfterFunc(ctx, func() { leader.signalGroup(unix.SIGKILL) })
			defer release()
			return s.children.wait(cmd, leader.markExited) == nil
		}
	case health != nil:
		path := health.GetPath()
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(int(health.GetPort()))) + path
		client := &http.Client{
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return func(ctx context.Context) bool {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return false
			}
			resp, err := client.Do(req)
			if err != nil {
				return false
			}
			_ = resp.Body.Close()
			return resp.StatusCode >= 200 && resp.StatusCode < 400
		}
	case len(ports) > 0:
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(ports[0])))
		return func(ctx context.Context) bool {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
			if err != nil {
				return false
			}
			_ = conn.Close()
			return true
		}
	default:
		return nil
	}
}
