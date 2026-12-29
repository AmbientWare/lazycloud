// Package supervisor is PID 1 in every workload container. It runs one runner
// process per slot over the local runner protocol, or a pod's command,
// captures output, kills a slot's process group on cancellation and reports
// to the agent over the container's ContainerLink socket. It serves the
// control API: processes, files, shells, SSH and port tunnels. It keeps a
// database pod's engine in the role the server directs.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// SocketEnv names the agent's ContainerLink socket inside the container.
const SocketEnv = "LAZYCLOUD_SUPERVISOR_SOCKET"

// TrafficSocketEnv names the socket inside the container on which the host's
// traffic program serves ContainerTraffic.
const TrafficSocketEnv = "LAZYCLOUD_TRAFFIC_SOCKET"

// MaxMessageBytes bounds link messages; task inputs and results are at most
// 16 MiB each.
const MaxMessageBytes = 64 << 20

const (
	minBackoff   = 50 * time.Millisecond
	maxBackoff   = 2 * time.Second
	flushTimeout = 30 * time.Second
)

// ErrLoadFailed reports that a runner could not load the handler. The
// supervisor sent LoadFailed before returning it.
var ErrLoadFailed = errors.New("a runner failed to load the handler")

// Config configures a supervisor.
type Config struct {
	// Socket is the agent's ContainerLink socket.
	Socket string
	// TrafficSocket is the traffic program's ContainerTraffic socket, which
	// carries the container API's calls.
	TrafficSocket string
	// APISocket is where the container API is served; empty serves none.
	APISocket string
	// Reap waits for orphaned processes, which PID 1 must do.
	Reap                   bool
	RefusedCredentialRetry time.Duration
	Logger                 *slog.Logger
}

// Supervisor owns the runner slots of one container.
type Supervisor struct {
	cfg      Config
	log      *slog.Logger
	out      *outbox
	children *children

	mu             sync.Mutex
	configure      *hostproto.Configure
	redact         *redactor
	slots          []*slot
	loaded         map[*slot]bool
	ready          bool
	loadFailedSent bool
	source         *source
	draining       bool

	workers httpWorkers

	sockets  []hostSocket
	detached atomic.Bool

	configured chan struct{}
	drain      chan struct{}
	finishing  chan struct{}
	finishOnce sync.Once
	flushed    atomic.Bool
}

// Run supervises until the agent drains the container (nil), a handler fails
// to load (ErrLoadFailed) or ctx ends. Cancelling ctx terminates every runner.
func Run(ctx context.Context, cfg Config) error {
	s := &Supervisor{
		cfg:        cfg,
		log:        cfg.Logger,
		out:        newOutbox(),
		children:   newChildren(),
		loaded:     make(map[*slot]bool),
		configured: make(chan struct{}),
		drain:      make(chan struct{}),
		finishing:  make(chan struct{}),
	}
	conn, err := dialHost(cfg.Socket)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	traffic, err := dialHost(cfg.TrafficSocket)
	if err != nil {
		return err
	}
	defer func() { _ = traffic.Close() }()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	if cfg.Reap {
		wg.Go(func() { s.children.reapOrphans(runCtx) })
	}
	client := hostproto.NewContainerLinkClient(conn)
	if cfg.APISocket != "" {
		wg.Go(func() {
			if err := s.serveAPI(runCtx, cfg.APISocket, hostproto.NewContainerTrafficClient(traffic)); err != nil {
				s.log.Error("container API stopped", "error", err)
			}
		})
	}
	var result error
	wg.Go(func() {
		result = s.work(runCtx, client)
		s.finishOnce.Do(func() { close(s.finishing) })
		select {
		case <-time.After(flushTimeout):
			s.log.Error("gave up delivering final messages to the agent")
			cancel()
		case <-runCtx.Done():
		}
	})
	linkErr := s.link(runCtx, client)
	cancel()
	wg.Wait()
	if result == nil && linkErr != nil && ctx.Err() == nil && !s.flushed.Load() {
		return linkErr
	}
	return result
}

func dialHost(socket string) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient("unix:"+socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: minBackoff, Multiplier: 1.6, Jitter: 0.2, MaxDelay: maxBackoff},
			MinConnectTimeout: time.Second,
		}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxMessageBytes), grpc.MaxCallSendMsgSize(MaxMessageBytes)),
	)
	if err != nil {
		return nil, fmt.Errorf("create a client of the host's socket %s: %w", socket, err)
	}
	return conn, nil
}

func (s *Supervisor) work(ctx context.Context, client hostproto.ContainerLinkClient) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for configure: %w", ctx.Err())
	case <-s.drain:
		return nil
	case <-s.configured:
	}
	s.mu.Lock()
	cfg, slots := s.configure, s.slots
	s.mu.Unlock()
	if root := cfg.GetPod().GetRoot(); root != "" {
		if err := enterRoot(root); err != nil {
			s.startFailed(&hostproto.RunnerError{Type: "DevboxRootError", Message: err.Error()})
			return ErrLoadFailed
		}
		if dockerdKeepsMountPrivilege := cfg.GetDocker(); !dockerdKeepsMountPrivilege {
			if err := dropMountPrivilege(); err != nil {
				s.startFailed(&hostproto.RunnerError{Type: "DevboxRootError", Message: err.Error()})
				return ErrLoadFailed
			}
		}
	}
	if path := cfg.GetControlSocket(); path != "" {
		ctl, err := newControl(s.log, s.children, cfg.GetPod().GetSsh())
		if err == nil {
			err = ctl.listen(ctx, path)
		}
		if err != nil {
			s.startFailed(&hostproto.RunnerError{Type: "SupervisorStartError", Message: err.Error()})
			return ErrLoadFailed
		}
		defer ctl.close()
		s.holdSocket(ctl)
		defer s.dropSocket(ctl)
	}
	if cfg.GetDocker() {
		docker, err := s.startDocker(ctx)
		if err != nil {
			s.startFailed(&hostproto.RunnerError{Type: "DockerStartError", Message: err.Error()})
			return ErrLoadFailed
		}
		defer docker.stop()
	}
	if cfg.GetPod() != nil {
		return s.runPod(ctx, cfg.GetPod(), client)
	}
	s.log.Info("starting runners", "slots", len(slots), "handler", cfg.GetHandler(), "http", cfg.GetHttp() != nil)
	var front *httpFront
	if cfg.GetHttp() != nil {
		var err error
		if front, err = s.listenHTTP(ctx, cfg); err != nil {
			s.startFailed(&hostproto.RunnerError{Type: "SupervisorStartError", Message: err.Error()})
			return ErrLoadFailed
		}
	}
	var serveErr error
	if front != nil {
		s.holdSocket(front)
	}
	g, gctx := errgroup.WithContext(ctx)
	if cfg.GetInProcess() && len(slots) > 1 && front == nil {
		g.Go(func() error { return s.runShared(gctx, cfg, slots) })
	} else {
		for _, sl := range slots {
			g.Go(func() error { return sl.run(gctx, cfg) })
		}
	}
	err := g.Wait()
	if front != nil {
		s.dropSocket(front)
		serveErr = front.close()
	}
	if err != nil {
		return fmt.Errorf("run slots: %w", err)
	}
	return serveErr
}

func (s *Supervisor) link(ctx context.Context, client hostproto.ContainerLinkClient) error {
	retry := hostproto.NewBackoff(minBackoff, maxBackoff)
	for {
		connected, err := s.connect(ctx, client)
		if s.flushed.Load() {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("agent link: %w", ctx.Err())
		}
		if connected {
			retry.Reset()
		}
		s.log.Warn("agent link lost", "error", err)
		if !hostproto.Sleep(ctx, retry.Next()) {
			return fmt.Errorf("agent link: %w", ctx.Err())
		}
	}
}

func (s *Supervisor) connect(ctx context.Context, client hostproto.ContainerLinkClient) (bool, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.Connect(streamCtx, grpc.WaitForReady(true))
	if err != nil {
		return false, fmt.Errorf("connect to agent: %w", err)
	}
	s.reattach(ctx)
	if ready := s.readyMessage(); ready != nil {
		if err := stream.Send(ready); err != nil {
			return true, fmt.Errorf("send slots ready: %w", err)
		}
	}
	recvDone := make(chan struct{})
	g, gctx := errgroup.WithContext(streamCtx)
	g.Go(func() error {
		defer close(recvDone)
		for {
			command, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return errors.New("agent closed the link")
			}
			if err != nil {
				return fmt.Errorf("receive command: %w", err)
			}
			s.handle(command)
		}
	})
	g.Go(func() error { return s.send(gctx, stream, recvDone) })
	if err := g.Wait(); err != nil {
		return true, fmt.Errorf("link stream: %w", err)
	}
	return true, nil
}

func (s *Supervisor) send(ctx context.Context, stream hostproto.ContainerLink_ConnectClient, recvDone <-chan struct{}) error {
	for {
		m := s.out.front()
		if m != nil {
			if err := stream.Send(m); err != nil {
				return fmt.Errorf("send to agent: %w", err)
			}
			s.out.pop()
			continue
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("send to agent: %w", ctx.Err())
		case <-s.out.wake:
		case <-s.finishing:
			if !s.out.empty() {
				continue
			}
			if err := stream.CloseSend(); err != nil {
				return fmt.Errorf("close link: %w", err)
			}
			s.flushed.Store(true)
			select {
			case <-recvDone:
			case <-ctx.Done():
			}
			return nil
		}
	}
}

func (s *Supervisor) handle(command *hostproto.SupervisorCommand) {
	switch body := command.GetBody().(type) {
	case *hostproto.SupervisorCommand_Configure:
		s.onConfigure(body.Configure)
	case *hostproto.SupervisorCommand_Run:
		s.onRun(body.Run)
	case *hostproto.SupervisorCommand_Cancel:
		s.cancel(body.Cancel.GetAttemptId())
	case *hostproto.SupervisorCommand_Drain:
		s.onDrain()
	case *hostproto.SupervisorCommand_Reload:
		s.onReload(body.Reload)
	case *hostproto.SupervisorCommand_Detach:
		s.onDetach()
	default:
		s.log.Warn("ignoring unknown supervisor command")
	}
}

// hostSocket is a socket served on the host's side of the container,
// which no checkpoint can hold.
type hostSocket interface {
	release()
	reopen(ctx context.Context) error
}

func (s *Supervisor) holdSocket(h hostSocket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sockets = append(s.sockets, h)
}

func (s *Supervisor) dropSocket(h hostSocket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sockets = slices.DeleteFunc(s.sockets, func(held hostSocket) bool { return held == h })
}

func (s *Supervisor) onDetach() {
	s.mu.Lock()
	sockets := slices.Clone(s.sockets)
	s.mu.Unlock()
	s.detached.Store(true)
	for _, h := range sockets {
		h.release()
	}
	s.log.Info("detached for a checkpoint")
	s.out.push(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Detached{Detached: &hostproto.Detached{}}})
}

func (s *Supervisor) reattach(ctx context.Context) {
	if !s.detached.Swap(false) {
		return
	}
	s.mu.Lock()
	sockets := slices.Clone(s.sockets)
	s.mu.Unlock()
	for _, h := range sockets {
		if err := h.reopen(ctx); err != nil {
			s.log.Error("reopening a socket after a checkpoint failed", "error", err)
		}
	}
	s.log.Info("reattached after a checkpoint")
}

func (s *Supervisor) onConfigure(c *hostproto.Configure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configure != nil {
		s.reloadLocked(c.GetChanges())
		return
	}
	if s.draining {
		return
	}
	s.configure, s.source = c, &source{changes: c.GetChanges()}
	s.redact = newRedactor(c.GetSecretEnv())
	if c.GetPod() != nil {
		close(s.configured)
		return
	}
	n := max(1, int(c.GetSlots()))
	for range n {
		sl := &slot{sup: s, buf: make([]byte, readChunk), next: make(chan *hostproto.RunAttempt, 1), reload: make(chan struct{}, 1)}
		if c.GetHttp() != nil {
			sl.http = s.workers.add()
		}
		s.slots = append(s.slots, sl)
	}
	close(s.configured)
}

func (s *Supervisor) onReload(reload *hostproto.Reload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked(reload.GetChanges())
}

func (s *Supervisor) reloadLocked(changes string) {
	if changes == s.source.changes {
		return
	}
	s.source = &source{changes: changes}
	for _, sl := range s.slots {
		if !sl.busyLocked() {
			s.slotStartingLocked(sl)
		}
		select {
		case sl.reload <- struct{}{}:
		default:
		}
	}
}

func (s *Supervisor) onRun(run *hostproto.RunAttempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := run.GetAttemptId()
	if s.runningLocked(id) != nil {
		return
	}
	sl := s.idleSlotLocked()
	if sl == nil {
		s.out.push(finishedMessage(unstarted(id)))
		return
	}
	sl.outMu.Lock()
	sl.switchAttemptLocked(id)
	sl.outMu.Unlock()
	sl.next <- run
}

func (s *Supervisor) idleSlotLocked() *slot {
	if s.draining {
		return nil
	}
	for _, sl := range s.slots {
		sl.outMu.Lock()
		idle := sl.attempt == "" && sl.http == nil
		sl.outMu.Unlock()
		if idle && s.loaded[sl] {
			return sl
		}
	}
	return nil
}

func (s *Supervisor) onDrain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return
	}
	s.draining = true
	close(s.drain)
}

// cancel ends an attempt and answers with an AttemptFinished without an
// outcome, after what it says of the slot the attempt held.
func (s *Supervisor) cancel(attempt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.out.push(finishedMessage(&hostproto.AttemptFinished{AttemptId: attempt})) }()
	sl := s.runningLocked(attempt)
	if sl == nil || sl.withdrawLocked() {
		return
	}
	sl.outMu.Lock()
	sl.cancelled = true
	p := sl.proc
	sl.outMu.Unlock()
	if p != nil {
		s.retireLocked(p)
		p.terminate()
	}
}

func (s *Supervisor) runningLocked(attempt string) *slot {
	for _, sl := range s.slots {
		sl.outMu.Lock()
		running := sl.attempt == attempt
		sl.outMu.Unlock()
		if running {
			return sl
		}
	}
	return nil
}

// source is what runners load. Each reload makes another, even one that names
// the changes of an earlier one, since a runner may have loaded the files
// between the two.
type source struct{ changes string }

// slotLoaded offers a slot whose runner loaded to attempts, and reports false
// for a runner that newer changes replace.
func (s *Supervisor) slotLoaded(sl *slot, p *runnerProcess) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.source != s.source {
		return false
	}
	s.loaded[sl] = true
	if s.ready {
		s.reportStartingLocked()
	} else if len(s.loaded) == len(s.slots) {
		s.ready = true
		s.out.push(s.slotsReadyLocked(nil))
	}
	return true
}

func (s *Supervisor) outdated(p *runnerProcess) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.source != s.source
}

func (s *Supervisor) retire(p *runnerProcess) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retireLocked(p)
}

// retireLocked offers no attempt to the slots of a runner that is ending.
func (s *Supervisor) retireLocked(p *runnerProcess) {
	for _, sl := range s.slots {
		sl.outMu.Lock()
		runs := sl.proc == p
		sl.outMu.Unlock()
		if runs {
			s.slotStartingLocked(sl)
		}
	}
}

func (s *Supervisor) slotStartingLocked(sl *slot) {
	if !s.loaded[sl] {
		return
	}
	delete(s.loaded, sl)
	if s.ready {
		s.reportStartingLocked()
	}
	sl.outMu.Lock()
	attempt := sl.attempt
	sl.outMu.Unlock()
	if sl.withdrawLocked() {
		s.out.push(finishedMessage(unstarted(attempt)))
	}
}

func (s *Supervisor) startingSlotsLocked() int32 {
	return arith.ClampInt32(len(s.slots) - len(s.loaded))
}

func (s *Supervisor) reportStartingLocked() {
	s.out.push(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Starting{
		Starting: &hostproto.SlotsStarting{Slots: s.startingSlotsLocked()},
	}})
}

func (s *Supervisor) slotsReadyLocked(running []string) *hostproto.SupervisorMessage {
	return &hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Ready{Ready: &hostproto.SlotsReady{
		RunningAttempts: running, Admits: true, StartingSlots: new(s.startingSlotsLocked()),
	}}}
}

func (s *Supervisor) readyMessage() *hostproto.SupervisorMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return nil
	}
	var running []string
	for _, sl := range s.slots {
		sl.outMu.Lock()
		if attempt, ok := sl.runningAttemptLocked(); ok {
			running = append(running, attempt)
		}
		sl.outMu.Unlock()
	}
	s.out.dropSlotStates()
	running = append(running, s.out.unreportedAttempts()...)
	return s.slotsReadyLocked(running)
}

func (s *Supervisor) heldSource() *source {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.source
}

func (s *Supervisor) startFailed(e *hostproto.RunnerError) { s.loadFailed(e, s.heldSource()) }

func (s *Supervisor) loadFailed(e *hostproto.RunnerError, from *source) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadFailedSent {
		return
	}
	s.loadFailedSent = true
	e.Message, e.Traceback = s.redact.all(e.GetMessage()), s.redact.all(e.GetTraceback())
	s.log.Error("handler failed to load", "type", e.GetType(), "message", e.GetMessage())
	s.out.push(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_LoadFailed{
		LoadFailed: &hostproto.LoadFailed{Error: e, Changes: from.changes},
	}})
}

func (s *Supervisor) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

func finishedMessage(f *hostproto.AttemptFinished) *hostproto.SupervisorMessage {
	return &hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Finished{Finished: f}}
}
