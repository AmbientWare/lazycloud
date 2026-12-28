package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/runnerproto"
)

const killGrace = 2 * time.Second

const (
	runnerFD = 3
	httpFD   = 4
)

type slot struct {
	sup *Supervisor

	outMu     sync.Mutex
	buf       []byte
	proc      *runnerProcess
	attempt   string
	cancelled bool

	// next holds an attempt the slot was given and has not taken yet.
	next        chan *hostproto.RunAttempt
	reload      chan struct{}
	http        *httpWorker
	shared      bool
	soleAttempt func() (string, bool)
}

type runnerProcess struct {
	cmd     *exec.Cmd
	conn    *net.UnixConn
	reader  *bufio.Reader
	pipes   []*outputPipe
	done    chan struct{}
	waitErr error

	mu     sync.Mutex
	exited bool
	kill   *time.Timer

	stopReaders context.CancelFunc
	readers     sync.WaitGroup

	httpAddr string
	source   *source
}

func (sl *slot) run(ctx context.Context, cfg *hostproto.Configure) error {
	for {
		from := sl.sup.heldSource()
		p, err := sl.start(ctx, cfg, from)
		if err != nil {
			sl.sup.loadFailed(&hostproto.RunnerError{Type: "RunnerStartError", Message: err.Error()}, from)
			return ErrLoadFailed
		}
		var restart bool
		if cfg.GetHttp() != nil {
			restart, err = sl.serveHTTP(ctx, p, cfg)
		} else {
			restart, err = sl.serve(ctx, p, cfg)
		}
		sl.stop(p)
		if !restart || sl.sup.isDraining() {
			return err
		}
		sl.sup.log.Info("restarting runner", "exit", describeExit(p.waitErr))
	}
}

func (sl *slot) serve(ctx context.Context, p *runnerProcess, cfg *hostproto.Configure) (bool, error) {
	stop := context.AfterFunc(ctx, p.terminate)
	defer stop()
	if loadErr := sl.load(p, cfg, 1); loadErr != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("load handler: %w", ctx.Err())
		}
		sl.sup.loadFailed(loadErr, p.source)
		return false, ErrLoadFailed
	}
	if !sl.sup.slotLoaded(sl, p) {
		return true, nil
	}
	loaded := time.Now()
	for {
		run, restart, err := sl.await(ctx, p, p.done)
		if run == nil {
			if restart && isClosed(p.done) && !hostproto.Sleep(ctx, time.Second-time.Since(loaded)) {
				return false, fmt.Errorf("restart runner: %w", ctx.Err())
			}
			return restart, err
		}
		if !sl.invoke(p, run) {
			return true, nil
		}
	}
}

// await returns the slot's next attempt, or none and whether another runner
// serves the slot after p, once p ended, is outdated, or the drain began.
func (sl *slot) await(ctx context.Context, p *runnerProcess, ended <-chan struct{}) (*hostproto.RunAttempt, bool, error) {
	for {
		if isClosed(ended) {
			sl.sup.retire(p)
			return nil, true, nil
		}
		if sl.sup.outdated(p) {
			return nil, true, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, fmt.Errorf("serve attempts: %w", ctx.Err())
		case <-ended:
		case <-sl.reload:
		case run := <-sl.next:
			return run, false, nil
		case <-sl.sup.drain:
			select {
			case run := <-sl.next:
				return run, false, nil
			default:
				return nil, false, nil
			}
		}
	}
}

func isClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// busyLocked reports whether the slot's runner was given an attempt. The
// caller holds the supervisor's lock, which gives attempts out.
func (sl *slot) busyLocked() bool {
	sl.outMu.Lock()
	defer sl.outMu.Unlock()
	return sl.attempt != "" && len(sl.next) == 0
}

// withdrawLocked takes back an attempt no runner was given yet, under the
// supervisor's lock.
func (sl *slot) withdrawLocked() bool {
	select {
	case <-sl.next:
	default:
		return false
	}
	sl.outMu.Lock()
	defer sl.outMu.Unlock()
	sl.switchAttemptLocked("")
	return true
}

func (sl *slot) invoke(p *runnerProcess, run *hostproto.RunAttempt) bool {
	input, err := resolveReferences(run.GetInput(), run.GetDependencies())
	if err != nil {
		return sl.finish(crashed(run.GetAttemptId(), "InvalidInput", err.Error()), true)
	}
	err = p.send(invokeFrame(run), input)
	var frame runnerproto.Frame
	if err == nil {
		frame, err = p.read()
	}
	if err == nil {
		var finished *hostproto.AttemptFinished
		if finished, err = attemptOutcome(run.GetAttemptId(), frame); err == nil {
			return sl.finish(finished, true)
		}
	}
	p.terminate()
	<-p.done
	message := fmt.Sprintf("runner exited during the attempt (%s)", describeExit(p.waitErr))
	if !errors.Is(err, errRunnerClosed) {
		message = fmt.Sprintf("runner protocol error: %v; %s", err, message)
	}
	return sl.finish(crashed(run.GetAttemptId(), "RunnerCrashed", message), false)
}

func (sl *slot) finish(finished *hostproto.AttemptFinished, alive bool) bool {
	s := sl.sup
	s.mu.Lock()
	defer s.mu.Unlock()
	sl.outMu.Lock()
	cancelled := sl.switchAttemptLocked("")
	p := sl.proc
	sl.outMu.Unlock()
	if cancelled {
		return false
	}
	switch {
	case !alive:
		s.retireLocked(p)
	case p.source != s.source:
		s.slotStartingLocked(sl)
	}
	s.redact.redactFailure(finished.GetFailure())
	s.out.push(finishedMessage(finished))
	return alive
}

func invokeFrame(run *hostproto.RunAttempt) runnerproto.Invoke {
	invoke := runnerproto.Invoke{
		Type:          runnerproto.InvokeTypeInvoke,
		TaskId:        run.GetTaskId(),
		AttemptId:     run.GetAttemptId(),
		AttemptNumber: new(max(int(run.GetAttemptNumber()), 1)),
		MaxAttempts:   new(max(int(run.GetMaxAttempts()), 1)),
		RetryOnError:  new(run.GetRetryOnError()),
	}
	if root := run.GetRootTaskId(); root != "" {
		invoke.RootTaskId = &root
	}
	if parent := run.GetParentTaskId(); parent != "" {
		invoke.ParentTaskId = &parent
	}
	if deadline := run.GetDeadline(); deadline != nil {
		invoke.Deadline = new(deadline.AsTime())
	}
	return invoke
}

func (sl *slot) start(ctx context.Context, cfg *hostproto.Configure, from *source) (_ *runnerProcess, err error) {
	command := cfg.GetRunnerCommand()
	if len(command) == 0 {
		return nil, errors.New("configure has no runner command")
	}
	var closers []func() error
	defer func() {
		if err != nil {
			for _, c := range closers {
				_ = c()
			}
		}
	}()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("create runner socket: %w", err)
	}
	parent := os.NewFile(uintptr(fds[0]), "runner-link")
	child := os.NewFile(uintptr(fds[1]), "runner-link")
	defer func() { _ = child.Close() }()
	link, err := net.FileConn(parent)
	_ = parent.Close()
	if err != nil {
		return nil, fmt.Errorf("open runner socket: %w", err)
	}
	closers = append(closers, link.Close)
	conn, ok := link.(*net.UnixConn)
	if !ok {
		return nil, fmt.Errorf("the runner socket is a %T", link)
	}

	p := &runnerProcess{conn: conn, reader: bufio.NewReaderSize(conn, 64<<10), done: make(chan struct{}), source: from}
	extra := []*os.File{child}
	if cfg.GetHttp() != nil {
		listener, addr, err := sl.sup.workers.listener()
		if err != nil {
			return nil, err
		}
		file, err := listener.File()
		_ = listener.Close()
		if err != nil {
			return nil, fmt.Errorf("pass the worker socket: %w", err)
		}
		defer func() { _ = file.Close() }()
		extra = append(extra, file)
		p.httpAddr = addr
	}
	writers := make([]*os.File, 0, 2)
	for _, stream := range []hostproto.LogStream{hostproto.LogStream_LOG_STREAM_STDOUT, hostproto.LogStream_LOG_STREAM_STDERR} {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("create output pipe: %w", err)
		}
		closers = append(closers, r.Close, w.Close)
		pipe, err := newOutputPipe(r, stream)
		if err != nil {
			return nil, fmt.Errorf("open output pipe: %w", err)
		}
		p.pipes = append(p.pipes, pipe)
		writers = append(writers, w)
	}

	// The slot terminates the whole process group itself, so no context kills
	// only the leader.
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = cfg.GetWorkingDirectory()
	cmd.Env = runnerEnvironment(cfg.GetHttp() != nil)
	cmd.Stdout, cmd.Stderr = writers[0], writers[1]
	cmd.ExtraFiles = extra
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sl.sup.children.start(cmd); err != nil {
		return nil, fmt.Errorf("start runner %q: %w", command[0], err)
	}
	for _, w := range writers {
		_ = w.Close()
	}
	p.cmd = cmd
	go p.wait(sl.sup.children)

	readCtx, stopReaders := context.WithCancel(ctx)
	p.stopReaders = stopReaders
	for _, pipe := range p.pipes {
		p.readers.Go(func() { sl.readOutput(readCtx, pipe) })
	}
	sl.outMu.Lock()
	sl.proc = p
	sl.outMu.Unlock()
	return p, nil
}

func (sl *slot) stop(p *runnerProcess) {
	_ = p.conn.Close()
	select {
	case <-p.done:
	case <-time.After(killGrace):
		p.terminate()
		<-p.done
	}
	p.mu.Lock()
	if p.kill != nil {
		p.kill.Stop()
	}
	p.mu.Unlock()
	sl.outMu.Lock()
	sl.flushPipesLocked()
	sl.proc = nil
	sl.outMu.Unlock()
	p.stopReaders()
	for _, pipe := range p.pipes {
		_ = pipe.file.Close()
	}
	p.readers.Wait()
}

// wait reaps the runner. Between exit and reaping the process group id
// cannot be reused, so its remaining members are killed then.
func (p *runnerProcess) wait(children *children) {
	pid := p.cmd.Process.Pid
	waitExitedUnreaped(pid)
	p.mu.Lock()
	p.exited = true
	_ = unix.Kill(-pid, unix.SIGKILL)
	p.mu.Unlock()
	p.waitErr = p.cmd.Wait()
	children.remove(pid)
	// A descendant may still hold the socket; shutting ours down unblocks reads
	// and writes, and what the runner sent before it exited can still be read.
	_ = errors.Join(p.conn.CloseRead(), p.conn.CloseWrite())
	close(p.done)
}

func (p *runnerProcess) signal(sig unix.Signal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.exited {
		_ = unix.Kill(-p.cmd.Process.Pid, sig)
	}
}

func (p *runnerProcess) terminate() {
	p.signal(unix.SIGTERM)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.kill == nil && !p.exited {
		p.kill = time.AfterFunc(killGrace, func() { p.signal(unix.SIGKILL) })
	}
}

var errRunnerClosed = errors.New("runner closed its socket")

func (p *runnerProcess) send(header any, payload []byte) error {
	return closedAsRunnerClosed(runnerproto.WriteFrame(p.conn, header, payload))
}

func (p *runnerProcess) read() (runnerproto.Frame, error) {
	frame, err := runnerproto.ReadFrame(p.reader)
	return frame, closedAsRunnerClosed(err)
}

func closedAsRunnerClosed(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, unix.ECONNRESET) || errors.Is(err, unix.EPIPE) {
		return errRunnerClosed
	}
	return err
}

func (sl *slot) load(p *runnerProcess, cfg *hostproto.Configure, concurrency int) *hostproto.RunnerError {
	load := runnerproto.Load{
		Type: runnerproto.LoadTypeLoad, ProtocolVersion: runnerproto.N1, Handler: cfg.GetHandler(),
		Concurrency: &concurrency, Hooks: hooksFrame(cfg.GetHooks()),
	}
	if h := cfg.GetHttp(); h != nil {
		kind, err := runnerHTTPKind(h.GetKind())
		if err != nil {
			return &hostproto.RunnerError{Type: "InvalidConfiguration", Message: err.Error()}
		}
		load.Http = &runnerproto.HttpServing{Kind: kind, Concurrency: max(1, int(h.GetConcurrency()))}
	}
	err := p.send(load, nil)
	var frame runnerproto.Frame
	if err == nil {
		frame, err = p.read()
	}
	if err == nil {
		switch frame.Type {
		case runnerproto.FrameLoaded:
			return nil
		case runnerproto.FrameLoadFailed:
			var failed runnerproto.LoadFailed
			if err = frame.Decode(&failed); err == nil {
				return runnerError(failed.Error)
			}
		case runnerproto.FrameLoad, runnerproto.FrameInvoke, runnerproto.FrameSucceeded, runnerproto.FrameFailed, runnerproto.FrameOutput:
			err = fmt.Errorf("unexpected %q frame while loading", frame.Type)
		default:
			err = fmt.Errorf("unknown %q frame while loading", frame.Type)
		}
	}
	p.terminate()
	<-p.done
	message := fmt.Sprintf("runner exited while loading the handler (%s)", describeExit(p.waitErr))
	if printed := sl.lastOutput(p); printed != "" {
		message += ":\n" + printed
	}
	if !errors.Is(err, errRunnerClosed) {
		message = fmt.Sprintf("runner protocol error: %v; %s", err, message)
	}
	return &hostproto.RunnerError{Type: "RunnerExited", Message: message}
}

func (sl *slot) lastOutput(p *runnerProcess) string {
	sl.outMu.Lock()
	defer sl.outMu.Unlock()
	sl.drainLocked(p)
	var printed []string
	for _, pipe := range p.pipes {
		if last := strings.TrimSpace(pipe.last); last != "" {
			printed = append(printed, last)
		}
	}
	return strings.Join(printed, "\n")
}

func attemptOutcome(attempt string, frame runnerproto.Frame) (*hostproto.AttemptFinished, error) {
	switch frame.Type {
	case runnerproto.FrameSucceeded:
		var succeeded runnerproto.Succeeded
		if err := frame.Decode(&succeeded); err != nil {
			return nil, err
		}
		if succeeded.AttemptId != attempt {
			return nil, fmt.Errorf("result for attempt %q while running %q", succeeded.AttemptId, attempt)
		}
		if !json.Valid(frame.Payload) {
			return nil, errors.New("the result is not JSON")
		}
		success := &hostproto.TaskSuccess{Result: frame.Payload}
		return &hostproto.AttemptFinished{AttemptId: attempt, Outcome: &hostproto.AttemptFinished_Success{Success: success}}, nil
	case runnerproto.FrameFailed:
		var failed runnerproto.Failed
		if err := frame.Decode(&failed); err != nil {
			return nil, err
		}
		if failed.AttemptId != attempt {
			return nil, fmt.Errorf("failure for attempt %q while running %q", failed.AttemptId, attempt)
		}
		return &hostproto.AttemptFinished{AttemptId: attempt, Outcome: &hostproto.AttemptFinished_Failure{
			Failure: &hostproto.TaskFailure{
				Kind:  hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_USER_ERROR,
				Error: runnerError(failed.Error),
				Final: pick.Value(failed.Final),
			},
		}}, nil
	case runnerproto.FrameLoad, runnerproto.FrameLoaded, runnerproto.FrameLoadFailed, runnerproto.FrameInvoke, runnerproto.FrameOutput:
		return nil, fmt.Errorf("unexpected %q frame during an attempt", frame.Type)
	}
	return nil, fmt.Errorf("unknown %q frame during an attempt", frame.Type)
}

func crashed(attempt, errorType, message string) *hostproto.AttemptFinished {
	return &hostproto.AttemptFinished{AttemptId: attempt, Outcome: &hostproto.AttemptFinished_Failure{
		Failure: &hostproto.TaskFailure{Kind: hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_CRASHED, Error: &hostproto.RunnerError{Type: errorType, Message: message}},
	}}
}

func unstarted(attempt string) *hostproto.AttemptFinished {
	return &hostproto.AttemptFinished{AttemptId: attempt, Outcome: &hostproto.AttemptFinished_Unstarted{Unstarted: &hostproto.TaskUnstarted{}}}
}

func hooksFrame(h *hostproto.LifecycleHooks) *runnerproto.LifecycleHooks {
	refs := func(r []string) *runnerproto.HookReferences {
		if len(r) == 0 {
			return nil
		}
		return &r
	}
	return &runnerproto.LifecycleHooks{
		OnStart: refs(h.GetOnStart()), OnRunning: refs(h.GetOnRunning()), OnSuccess: refs(h.GetOnSuccess()),
		OnError: refs(h.GetOnError()), OnRetry: refs(h.GetOnRetry()), OnFailure: refs(h.GetOnFailure()), OnFinish: refs(h.GetOnFinish()),
		OnStop: refs(h.GetOnStop()),
	}
}

func runnerError(e runnerproto.RunnerError) *hostproto.RunnerError {
	out := &hostproto.RunnerError{Type: e.Type, Message: e.Message}
	if e.Traceback != nil {
		out.Traceback = *e.Traceback
	}
	return out
}

func runnerEnvironment(http bool) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, SocketEnv+"=") {
			env = append(env, kv)
		}
	}
	env = append(env, fmt.Sprintf("LAZYCLOUD_RUNNER_FD=%d", runnerFD))
	if http {
		env = append(env, fmt.Sprintf("LAZYCLOUD_HTTP_FD=%d", httpFD))
	}
	return env
}

func runnerHTTPKind(k hostproto.HttpKind) (runnerproto.HttpKind, error) {
	switch k {
	case hostproto.HttpKind_HTTP_KIND_ENDPOINT:
		return runnerproto.Endpoint, nil
	case hostproto.HttpKind_HTTP_KIND_WEB:
		return runnerproto.Web, nil
	case hostproto.HttpKind_HTTP_KIND_REALTIME:
		return runnerproto.Realtime, nil
	case hostproto.HttpKind_HTTP_KIND_UNSPECIFIED:
	}
	return "", fmt.Errorf("unsupported http kind %s", k)
}

func describeExit(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}
