package agent

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/mount"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"

	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	claimWaitSeconds    = 20
	completeCallTimeout = 15 * time.Second
	cancelledRetention  = 10 * time.Minute
	maxCancelled        = 4096
	exitSettle          = 10 * time.Second
	stopKillSeconds     = 5
)

type containerRuntime struct {
	InProcess bool                      `json:"in_process,omitempty"`
	Hooks     *hostproto.LifecycleHooks `json:"hooks,omitempty"`
	SecretEnv []string                  `json:"secret_env,omitempty"`
}

func runtimeOf(spec *hostproto.StartContainer) containerRuntime {
	return containerRuntime{
		InProcess: spec.GetFunction().GetInProcess(),
		Hooks:     spec.GetFunction().GetHooks(),
		SecretEnv: slices.Sorted(maps.Keys(spec.GetSecrets())),
	}
}

type container struct {
	a              *Agent
	log            *slog.Logger
	id             string
	dir            string
	handler        string
	slots          int
	runtime        containerRuntime
	logs           *logBatcher[*hostproto.LogLine]
	http           *hostproto.HttpServing
	requests       *http.Transport
	pod            *hostproto.PodProcess
	docker         bool
	checkpointable bool
	control        *http.Transport
	ports          *http.Transport
	network        networkState
	disks          diskSet
	apiCalls       chan struct{}
	detached       chan struct{}

	work         context.Context
	cancelWork   context.CancelFunc
	claims       context.Context
	cancelClaims context.CancelFunc
	slotFree     chan struct{}
	gone         chan struct{}
	completions  sync.WaitGroup
	firstServed  chan struct{}
	served       func()

	mu            sync.Mutex
	phase         hostproto.ContainerPhase
	exit          *hostproto.ContainerExit
	exitedAt      time.Time
	cleaned       bool
	started       bool
	running       map[string]struct{}
	completing    map[string]struct{}
	cancelled     cancelledAttempts
	stopping      bool
	grace         time.Duration
	loadError     *hostproto.RunnerError
	commandExit   *int32
	restoreFailed string
	volumeLost    string
	link          *link
	claiming      bool
	isBuild       bool

	underAgentMu struct {
		gpus []string
	}
	startup   []*hostproto.StartupStage
	created   time.Time
	startSpan trace.Span
	traces    map[string]attemptTrace

	usage atomic.Pointer[usageSource]
}

type attemptTrace struct {
	task string
	span trace.Span
}

func (a *Agent) newContainer(id, handler string, slots int, httpServing *hostproto.HttpServing, phase hostproto.ContainerPhase) *container {
	c := &container{
		a:          a,
		log:        a.log.With("container_id", id),
		id:         id,
		dir:        filepath.Join(a.cfg.StateDir, "containers", id),
		handler:    handler,
		slots:      max(1, slots),
		http:       httpServing,
		phase:      phase,
		running:    make(map[string]struct{}),
		completing: make(map[string]struct{}),
		traces:     make(map[string]attemptTrace),
		cancelled:  cancelledAttempts{at: make(map[string]time.Time)},
		slotFree:   make(chan struct{}, 1),
		gone:       make(chan struct{}),
		apiCalls:   make(chan struct{}, maxContainerAPICalls),
		detached:   make(chan struct{}, 1),
	}
	c.firstServed = make(chan struct{})
	c.served = sync.OnceFunc(func() { close(c.firstServed) })
	if httpServing != nil {
		c.requests = socketTransport(filepath.Join(c.linkDir(), httpSocketName))
	}
	control := filepath.Join(c.linkDir(), controlSocketName)
	c.control = socketTransport(control)
	c.ports = portTransport(control)
	c.work, c.cancelWork = context.WithCancel(a.ctx)
	c.claims, c.cancelClaims = context.WithCancel(c.work)
	c.logs = containerLogs(a.payload, id, c.log)
	if phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.cancelWork()
		close(c.gone)
	} else {
		a.goOwned(func(context.Context) { c.logs.run(c.work) }) //nolint:contextcheck // logs live as long as the container's work
	}
	return c
}

func (c *container) workspaceDir() string { return filepath.Join(c.dir, "workspace") }
func (c *container) linkDir() string      { return filepath.Join(c.a.cfg.SocketDir, c.id) }
func (c *container) dockerName() string   { return "lazycloud-" + c.id }

func (c *container) configure() *hostproto.Configure {
	configure := &hostproto.Configure{
		SecretEnv:     c.runtime.SecretEnv,
		ControlSocket: containerControlSocket,
		Docker:        c.docker,
	}
	if c.pod != nil {
		configure.Pod = c.pod
		configure.WorkingDirectory = c.pod.GetWorkingDirectory()
		return configure
	}
	configure.Handler = c.handler
	configure.Slots = int32(c.slots) //nolint:gosec // slots come from an int32
	configure.RunnerCommand = []string{"python3", "-m", "runner"}
	configure.WorkingDirectory = containerWorkspace
	configure.InProcess = c.runtime.InProcess
	configure.Hooks = c.runtime.Hooks
	if c.http != nil {
		configure.Http = c.http
		configure.HttpSocket = containerLinkDir + "/" + httpSocketName
	}
	return configure
}

func (c *container) snapshot() *hostproto.ContainerReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	running := make([]string, 0, len(c.running))
	for attempt := range c.running {
		running = append(running, attempt)
	}
	slices.Sort(running)
	return &hostproto.ContainerReport{
		ContainerId:     c.id,
		Phase:           c.phase,
		Exit:            c.exit,
		ObservedAt:      timestamppb.Now(),
		RunningAttempts: running,
		Startup:         slices.Clone(c.startup),
		RestoreFailed:   c.restoreFailed,
		NetworkVersion:  c.network.reportedVersion(),
		NetworkError:    c.network.reportedFailure(),
	}
}

func (c *container) addStage(kind hostproto.StartupStageKind, started, finished time.Time, cached bool) {
	c.mu.Lock()
	c.startup = append(c.startup, &hostproto.StartupStage{Kind: kind,
		StartedAt: timestamppb.New(started), FinishedAt: timestamppb.New(finished), Cached: cached})
	c.mu.Unlock()
	c.report()
}

func (c *container) reachable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started && c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
}

func (c *container) report() {
	c.a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_Container{Container: c.snapshot()}})
}

func (c *container) launch(ctx context.Context, spec *hostproto.StartContainer) {
	startCtx, span := telemetry.StartIn(c.work, c.a.tracer(), spec.GetTraceparent(), "agent.start", trace.WithAttributes( //nolint:contextcheck // as prepare
		telemetry.Container(c.id), telemetry.Host(c.a.identity.HostID), attribute.String(telemetry.AttrImage, spec.GetImage())))
	c.mu.Lock()
	c.startSpan = span
	c.mu.Unlock()
	if err := c.prepare(startCtx, spec); err != nil { //nolint:contextcheck // stopping cancels preparation, not the watch
		c.endStart(err)
		reason := hostproto.ExitReason_EXIT_REASON_START_FAILED
		if c.isStopping() {
			reason = hostproto.ExitReason_EXIT_REASON_STOPPED
		}
		c.log.Warn("container did not start", "error", err, "reason", reason)
		c.mu.Lock()
		message := cmp.Or(c.volumeLost, err.Error())
		c.mu.Unlock()
		c.exited(&hostproto.ContainerExit{Reason: reason, Message: message})
		return
	}
	c.mu.Lock()
	c.started = true
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING {
		c.phase = hostproto.ContainerPhase_CONTAINER_PHASE_STARTING
	}
	stopping := c.stopping
	l := c.link
	c.mu.Unlock()
	c.report()
	l.serve()
	if stopping {
		c.a.goOwned(c.stopRunning)
	}
	c.watch(ctx)
}

type pendingHolder struct {
	result  chan error
	cancel  context.CancelFunc
	awaited bool
}

func (c *container) startHolderAlongside(ctx context.Context) *pendingHolder {
	ctx, cancel := context.WithCancel(ctx)
	h := &pendingHolder{result: make(chan error, 1), cancel: cancel}
	go func() {
		h.result <- telemetry.Step(ctx, "agent.network_holder", func(ctx context.Context) error { return c.a.startHolder(ctx, c) })
	}()
	return h
}

func (h *pendingHolder) await() error {
	h.awaited = true
	return <-h.result
}

func (h *pendingHolder) settle(prepareErr error) {
	if prepareErr != nil {
		h.cancel()
	}
	if !h.awaited {
		<-h.result
	}
	h.cancel()
}

func (c *container) prepare(ctx context.Context, spec *hostproto.StartContainer) (err error) {
	pod := spec.GetPod()
	if pod == nil && spec.GetFunction().GetHandler() == "" {
		return fmt.Errorf("start has neither a function handler nor a pod")
	}
	if spec.GetDocker() && c.a.cfg.OCIRuntime != runtimeRunsc && !c.a.cfg.AllowPrivilegedDocker {
		return fmt.Errorf("this host runs containers with %s, where a Docker daemon needs host privilege; it runs docker_enabled containers only under runsc or with -allow-privileged-docker", c.a.cfg.OCIRuntime)
	}
	if spec.GetDocker() && restricts(pod.GetNetwork()) {
		return fmt.Errorf("a container with docker_enabled cannot limit its network: nested containers would bypass the policy")
	}
	var holder *pendingHolder
	if c.checkpointable {
		holder = c.startHolderAlongside(ctx)
		defer func() { holder.settle(err) }()
	}
	var runtime string
	if version := spec.GetPythonVersion(); pod == nil || version != "" {
		var err error
		if runtime, err = c.a.pythonRuntime(version); err != nil {
			return err
		}
	}
	var gpus []string
	if n := int(spec.GetResources().GetGpuCount()); n > 0 {
		var err error
		if gpus, err = c.a.allocateGPUs(c, n); err != nil {
			return err
		}
	}

	began := time.Now()
	tracing, err := c.a.layers.start(ctx, c.log, c.id, spec)
	if err != nil {
		return err
	}
	if tracing == startupTraced {
		c.a.goOwned(func(ctx context.Context) {
			if trace := c.a.layers.await(ctx, c.log, c.id, c.firstServed); trace != nil {
				c.a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_StartupTrace{StartupTrace: &hostproto.StartupTrace{ContainerId: c.id, Trace: trace}}})
			}
		})
	}
	c.a.volumes.warm(c, spec)
	pullCtx, pull := telemetry.Start(ctx, "agent.image_pull")
	pulled, err := c.a.images.ensure(pullCtx, spec.GetImage(), spec.GetImageAuth(), spec.GetImagePlatform())
	pull.SetAttributes(attribute.Bool("lazycloud.pulled", pulled))
	telemetry.Fail(pull, err)
	if err != nil {
		return err
	}
	if pod != nil {
		process, err := c.a.podProcess(ctx, spec)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.pod = process
		c.mu.Unlock()
	}
	imageReady := time.Now()
	c.addStage(hostproto.StartupStageKind_STARTUP_STAGE_KIND_IMAGE, began, imageReady, !pulled)

	if !pod.GetDevbox() {
		if err := telemetry.Step(ctx, "agent.source", func(ctx context.Context) error { return c.prepareWorkspace(ctx, spec.GetSource()) }); err != nil {
			return err
		}
	}
	stageEnd := time.Now()
	c.addStage(hostproto.StartupStageKind_STARTUP_STAGE_KIND_SOURCE, imageReady, stageEnd, false)

	if pod.GetDevbox() && !slices.ContainsFunc(spec.GetDisks(), func(d *hostproto.DiskAttachment) bool { return d.GetMountPath() == "/" }) {
		return fmt.Errorf("a devbox needs a disk mounted at /")
	}
	var diskBinds []mount.Mount
	if len(spec.GetDisks()) > 0 {
		diskStart := stageEnd
		err := telemetry.Step(ctx, "agent.disks", func(ctx context.Context) error {
			var err error
			diskBinds, err = c.attachDisks(ctx, spec.GetDisks(), pod.GetDevbox())
			return err
		}, attribute.Int("lazycloud.disks", len(spec.GetDisks())), attribute.Bool("lazycloud.devbox", pod.GetDevbox()))
		if err != nil {
			return err
		}
		stageEnd = time.Now()
		c.addStage(hostproto.StartupStageKind_STARTUP_STAGE_KIND_DISK, diskStart, stageEnd, false)
	}

	l, err := listenLink(ctx, c, c.linkDir())
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.link = l
	c.mu.Unlock()
	var slice string
	var binds []mount.Mount
	err = telemetry.Step(ctx, "agent.volumes", func(ctx context.Context) error {
		var err error
		slice, binds, err = c.a.volumes.mount(ctx, c, spec)
		return err
	}, attribute.Int("lazycloud.volumes", len(spec.GetVolumes())))
	if err != nil {
		return err
	}
	binds = append(binds, diskBinds...)
	var restore *restorePoint
	if spec.GetRestore() != nil {
		err = telemetry.Step(ctx, "agent.restore_fetch", func(ctx context.Context) error {
			var err error
			restore, err = c.prepareRestore(ctx, spec.GetRestore())
			return err
		})
	} else {
		restore, err = c.prepareRestore(ctx, nil)
	}
	if err != nil {
		return err
	}
	if holder != nil {
		if err := holder.await(); err != nil {
			return err
		}
		if err := c.applyStartNetwork(ctx, pod.GetNetwork()); err != nil {
			return err
		}
	}
	err = telemetry.Step(ctx, "agent.create", func(ctx context.Context) error {
		return c.a.createAndStart(ctx, c, spec, runtime, slice, binds, gpus, restore)
	}, attribute.Bool("lazycloud.restore", restore != nil))
	if err != nil {
		return err
	}
	if !c.checkpointable {
		if err := c.applyStartNetwork(ctx, pod.GetNetwork()); err != nil {
			return err
		}
	}
	created := time.Now()
	c.mu.Lock()
	c.created = created
	c.mu.Unlock()
	c.addStage(hostproto.StartupStageKind_STARTUP_STAGE_KIND_CREATE, stageEnd, created, false)
	c.watchUsage(ctx)
	c.log.Info("container started",
		"image_pulled", pulled,
		"image_ms", imageReady.Sub(began).Milliseconds(),
		"start_ms", created.Sub(imageReady).Milliseconds(),
	)
	return nil
}

func (a *Agent) pythonRuntime(version string) (string, error) {
	if version == "" || !filepath.IsLocal(version) || filepath.Base(version) != version {
		return "", fmt.Errorf("python version %q is not a runtime name", version)
	}
	runtime := filepath.Join(a.cfg.RuntimeDir, version)
	if info, err := os.Stat(runtime); err != nil || !info.IsDir() {
		return "", fmt.Errorf("python runtime %s is not installed at %s", version, runtime)
	}
	return runtime, nil
}

func (c *container) prepareWorkspace(ctx context.Context, source *hostproto.Source) error {
	if source == nil && c.pod != nil {
		if err := os.MkdirAll(c.workspaceDir(), 0o755); err != nil { //nolint:gosec // the container reads its workspace
			return fmt.Errorf("create workspace: %w", err)
		}
		return nil
	}
	archive, err := c.a.sources.fetch(ctx, source)
	if err != nil {
		return err
	}
	return extractWorkspace(archive, c.workspaceDir())
}

func (c *container) watch(ctx context.Context) {
	for {
		err := c.a.waitNotRunning(ctx, c.dockerName())
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		c.log.Warn("waiting for container exit failed", "error", err)
		if !hostproto.Sleep(ctx, time.Second) {
			return
		}
	}
	c.observeExit(ctx)
}

func (c *container) observeExit(ctx context.Context) {
	close(c.gone)
	state, inspectErr := c.a.exitState(ctx, c.dockerName())
	c.mu.Lock()
	l := c.link
	c.mu.Unlock()
	if l != nil {
		l.close(exitSettle)
	}
	settled := make(chan struct{})
	c.a.goOwned(func(context.Context) {
		c.completions.Wait()
		close(settled)
	})
	timer := time.NewTimer(exitSettle)
	select {
	case <-settled:
	case <-timer.C:
		c.log.Warn("reporting exit before every completion was delivered")
	}
	timer.Stop()
	flushCtx, cancel := context.WithTimeout(ctx, exitSettle)
	c.logs.waitFlushed(flushCtx, c.logs.mark())
	cancel()

	exit := &hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_CRASHED}
	if inspectErr != nil {
		exit.Message = inspectErr.Error()
	} else {
		exit.ExitCode = pick.ClampInt32(state.ExitCode)
		exit.Message = fmt.Sprintf("container exited with code %d", state.ExitCode)
		if state.Error != "" {
			exit.Message += ": " + state.Error
		}
	}
	c.mu.Lock()
	switch {
	case c.stopping:
		exit.Reason = hostproto.ExitReason_EXIT_REASON_STOPPED
	case c.loadError != nil:
		exit.Reason = hostproto.ExitReason_EXIT_REASON_LOAD_ERROR
		exit.Error = c.loadError
		exit.Message = c.loadError.GetMessage()
	case inspectErr == nil && state.OOMKilled:
		exit.Reason = hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY
	case c.commandExit != nil:
		exit.Reason = hostproto.ExitReason_EXIT_REASON_EXITED
		exit.ExitCode = *c.commandExit
		exit.Message = fmt.Sprintf("the command exited with code %d", *c.commandExit)
	case c.volumeLost != "":
		exit.Message = c.volumeLost
	}
	c.mu.Unlock()
	c.exited(exit)
}

func (c *container) exited(exit *hostproto.ContainerExit) {
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	c.phase = hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
	c.exit = exit
	c.exitedAt = time.Now()
	c.running = map[string]struct{}{}
	l := c.link
	span := c.startSpan
	c.startSpan = nil
	for attempt, t := range c.traces {
		t.span.SetStatus(otelcodes.Error, "the container exited")
		t.span.End()
		delete(c.traces, attempt)
	}
	c.mu.Unlock()
	if span != nil {
		span.SetStatus(otelcodes.Error, "exited before it was ready: "+exit.GetMessage())
		span.End()
	}
	c.a.goOwned(func(ctx context.Context) { c.a.layers.release(ctx, c.log, c.id) })
	c.cancelWork()
	if l != nil {
		l.close(0)
	}
	c.log.Info("container exited", "reason", exit.GetReason(), "message", exit.GetMessage())
	c.report()
}

func (c *container) cleanup(ctx context.Context) {
	c.mu.Lock()
	if c.cleaned || c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	c.cleaned = true
	c.mu.Unlock()
	if c.requests != nil {
		c.requests.CloseIdleConnections()
	}
	c.control.CloseIdleConnections()
	c.ports.CloseIdleConnections()
	if err := c.a.removeContainer(ctx, c.dockerName()); err != nil {
		c.log.Warn("removing docker container failed", "error", err)
	}
	c.a.volumes.release(ctx, c.id)
	if c.checkpointable {
		if err := c.a.removeContainer(ctx, c.holderName()); err != nil {
			c.log.Warn("removing the network holder failed", "error", err)
		}
	}
	c.a.requestRelease()
	for _, dir := range []string{c.dir, c.linkDir()} {
		if err := os.RemoveAll(dir); err != nil {
			c.log.Warn("removing container directory failed", "dir", dir, "error", err)
		}
	}
}

func (c *container) expired(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED && c.cleaned && now.Sub(c.exitedAt) > exitRetention
}

func (c *container) detach() {
	c.mu.Lock()
	l := c.link
	c.mu.Unlock()
	if l != nil {
		l.close(0)
	}
}

func (c *container) failVolume(ctx context.Context, reason string) {
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	c.volumeLost = reason
	started := c.started
	c.mu.Unlock()
	if !started {
		c.cancelWork()
	}
	if err := c.a.stopDocker(ctx, c.dockerName(), 0); err != nil {
		c.log.Warn("stopping a container whose volume mount died failed", "error", err)
	}
}

func (c *container) hasExited() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
}

func (c *container) reload() {
	c.mu.Lock()
	l := c.link
	c.mu.Unlock()
	if l != nil {
		l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Reload{Reload: &hostproto.Reload{}}})
	}
}

func (c *container) servesHTTP() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.http != nil && c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_READY
}

func (c *container) isStopping() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopping
}

func (c *container) stop(grace time.Duration) {
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		c.report()
		return
	}
	if c.stopping {
		c.mu.Unlock()
		return
	}
	c.stopping = true
	c.grace = grace
	started := c.started
	c.mu.Unlock()
	c.cancelClaims()
	if !started || c.isBuild {
		c.cancelWork()
		return
	}
	c.a.goOwned(c.stopRunning)
}

func (c *container) stopRunning(ctx context.Context) {
	c.mu.Lock()
	grace, l := c.grace, c.link
	c.mu.Unlock()
	l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Drain{Drain: &hostproto.Drain{}}})
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-c.gone:
		return
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	c.log.Info("drain grace expired; stopping container", "grace", grace)
	if err := c.a.stopDocker(ctx, c.dockerName(), stopKillSeconds); err != nil {
		c.log.Warn("stopping docker container failed", "error", err)
	}
}

func (c *container) onSupervisorMessage(ctx context.Context, m *hostproto.SupervisorMessage) {
	switch body := m.GetBody().(type) {
	case *hostproto.SupervisorMessage_Ready:
		c.onReady(ctx, body.Ready)
	case *hostproto.SupervisorMessage_LoadFailed:
		c.mu.Lock()
		c.loadError = body.LoadFailed.GetError()
		c.mu.Unlock()
		c.log.Warn("handler failed to load", "type", c.loadError.GetType(), "message", c.loadError.GetMessage())
	case *hostproto.SupervisorMessage_Finished:
		c.onFinished(body.Finished)
	case *hostproto.SupervisorMessage_CommandExited:
		c.onCommandExited(body.CommandExited)
	case *hostproto.SupervisorMessage_Detached:
		select {
		case c.detached <- struct{}{}:
		default:
		}
	case *hostproto.SupervisorMessage_Output:
		o := body.Output
		c.logs.append(ctx, &hostproto.LogLine{
			AttemptId: o.GetAttemptId(), RequestId: o.GetRequestId(), Stream: o.GetStream(), Data: o.GetData(), Time: o.GetTime(),
		})
	default:
		c.log.Warn("ignoring unknown supervisor message")
	}
}

func (c *container) onReady(ctx context.Context, ready *hostproto.SlotsReady) {
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	running := map[string]struct{}{}
	now := time.Now()
	for _, attempt := range ready.GetRunningAttempts() {
		if !c.cancelled.has(attempt, now) {
			running[attempt] = struct{}{}
		}
	}
	for _, attempt := range c.link.queuedAttempts() {
		running[attempt] = struct{}{}
	}
	for attempt := range c.completing {
		running[attempt] = struct{}{}
	}
	c.running = running
	changed := c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_READY
	c.phase = hostproto.ContainerPhase_CONTAINER_PHASE_READY
	var span trace.Span
	if changed && !c.created.IsZero() {
		c.startup = append(c.startup, &hostproto.StartupStage{Kind: hostproto.StartupStageKind_STARTUP_STAGE_KIND_RUNTIME,
			StartedAt: timestamppb.New(c.created), FinishedAt: timestamppb.New(now)})
		span, c.startSpan = c.startSpan, nil
	}
	startClaims := !c.claiming && !c.stopping && c.http == nil && c.pod == nil
	c.claiming = c.claiming || startClaims
	created := c.created
	c.mu.Unlock()
	if span != nil {
		_, runtime := telemetry.Start(trace.ContextWithSpan(ctx, span), "agent.runtime", trace.WithTimestamp(created))
		runtime.End()
		span.End()
	}
	c.signalSlotFree()
	if changed {
		c.log.Info("container ready", "running", len(running))
		c.report()
	}
	if startClaims {
		c.a.goOwned(func(context.Context) { c.claimLoop(c.claims) }) //nolint:contextcheck // claims end when the container starts stopping
	}
}

func (c *container) signalSlotFree() {
	select {
	case c.slotFree <- struct{}{}:
	default:
	}
}

func (c *container) freeSlots() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.slots - len(c.running)
}

func (c *container) claimLoop(ctx context.Context) {
	retry := hostproto.NewBackoff(callRetryFirst, callRetryLimit)
	for ctx.Err() == nil {
		free := c.freeSlots()
		if free <= 0 {
			select {
			case <-ctx.Done():
				return
			case <-c.slotFree:
			}
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, (claimWaitSeconds+10)*time.Second)
		response, err := c.a.payload.ClaimTasks(callCtx, &hostproto.ClaimTasksRequest{
			ContainerId: c.id,
			MaxTasks:    int32(free), //nolint:gosec // bounded by slots
			WaitSeconds: claimWaitSeconds,
		})
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			level := slog.LevelWarn
			if status.Code(err) == codes.FailedPrecondition {
				level = slog.LevelDebug
			}
			delay := retry.Next()
			c.log.Log(ctx, level, "claim failed", "error", err, "retry_in", delay)
			if !hostproto.Sleep(ctx, delay) {
				return
			}
			continue
		}
		retry.Reset()
		for _, task := range response.GetTasks() {
			c.dispatch(task)
		}
	}
}

func (c *container) dispatch(task *hostproto.ClaimedTask) {
	attempt := task.GetAttemptId()
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	if c.cancelled.has(attempt, time.Now()) {
		c.mu.Unlock()
		c.log.Info("dropping claimed attempt that was already cancelled", "attempt_id", attempt)
		return
	}
	c.running[attempt] = struct{}{}
	_, span := telemetry.StartIn(c.work, c.a.tracer(), task.GetTraceparent(), "attempt", trace.WithAttributes( //nolint:spancheck // Completion or cancel ends it.
		telemetry.Task(task.GetTaskId()), attribute.String("lazycloud."+telemetry.KeyAttempt, attempt),
		telemetry.Container(c.id), telemetry.Host(c.a.identity.HostID)))
	c.traces[attempt] = attemptTrace{task: task.GetTaskId(), span: span}
	l := c.link
	c.mu.Unlock()
	l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Run{Run: &hostproto.RunAttempt{
		TaskId:        task.GetTaskId(),
		AttemptId:     attempt,
		InputEncoding: task.GetInputEncoding(),
		Input:         task.GetInput(),
		Deadline:      task.GetDeadline(),
		AttemptNumber: task.GetAttemptNumber(),
		MaxAttempts:   task.GetMaxAttempts(),
		RootTaskId:    task.GetRootTaskId(),
		ParentTaskId:  task.GetParentTaskId(),
		Dependencies:  task.GetDependencies(),
	}}})
}

func (c *container) cancelAttempt(attempt string) {
	c.mu.Lock()
	c.cancelled.add(attempt, time.Now())
	delete(c.running, attempt)
	if t, ok := c.traces[attempt]; ok {
		t.span.SetStatus(otelcodes.Error, "cancelled")
		t.span.End()
		delete(c.traces, attempt)
	}
	l := c.link
	c.mu.Unlock()
	c.signalSlotFree()
	if l != nil {
		l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Cancel{Cancel: &hostproto.CancelSlot{AttemptId: attempt}}})
	}
}

func (c *container) onFinished(finished *hostproto.AttemptFinished) {
	attempt := finished.GetAttemptId()
	c.mu.Lock()
	_, running := c.running[attempt]
	_, completing := c.completing[attempt]
	if !running || completing {
		c.mu.Unlock()
		c.log.Debug("ignoring outcome for an attempt that awaits none", "attempt_id", attempt, "completing", completing)
		return
	}
	c.completing[attempt] = struct{}{}
	c.mu.Unlock()
	c.served()
	seq := c.logs.mark()
	c.completions.Add(1)
	c.a.goOwned(func(context.Context) {
		defer c.completions.Done()
		c.complete(c.work, seq, finished) //nolint:contextcheck // delivery lasts as long as the container's work
		c.mu.Lock()
		delete(c.running, attempt)
		delete(c.completing, attempt)
		c.mu.Unlock()
		c.signalSlotFree()
	})
}

func (c *container) complete(ctx context.Context, seq uint64, finished *hostproto.AttemptFinished) {
	c.logs.waitFlushed(ctx, seq)
	request := &hostproto.CompleteTaskRequest{ContainerId: c.id, AttemptId: finished.GetAttemptId()}
	switch outcome := finished.GetOutcome().(type) {
	case *hostproto.AttemptFinished_Success:
		request.Outcome = &hostproto.CompleteTaskRequest_Success{Success: outcome.Success}
	case *hostproto.AttemptFinished_Failure:
		request.Outcome = &hostproto.CompleteTaskRequest_Failure{Failure: outcome.Failure}
	default:
		c.log.Error("attempt finished without an outcome", "attempt_id", finished.GetAttemptId())
		return
	}
	ctx, span := c.attemptSpan(ctx, finished.GetAttemptId())
	defer span.End()
	deliverOutcome(ctx, c.a.drain, c.log.With("attempt_id", finished.GetAttemptId()), "task", completeCallTimeout, func(ctx context.Context) error {
		_, err := c.a.payload.CompleteTask(ctx, request)
		return err //nolint:wrapcheck // deliverOutcome reads the call's status.
	})
}

func deliverOutcome(retries, calls context.Context, log *slog.Logger, what string, timeout time.Duration, send func(context.Context) error) {
	retry := hostproto.NewBackoff(callRetryFirst, callRetryLimit)
	for calls.Err() == nil {
		call, cancel := context.WithTimeout(context.WithoutCancel(retries), timeout)
		stop := context.AfterFunc(calls, cancel)
		err := send(call)
		stop()
		cancel()
		switch {
		case err == nil:
			return
		case status.Code(err) == codes.FailedPrecondition:
			log.Info("the server no longer wants this outcome", "outcome", what, "error", err)
			return
		case !retryable(err) || retries.Err() != nil:
			log.Error("delivering an outcome failed", "outcome", what, "error", err)
			return
		}
		delay := retry.Next()
		log.Warn("delivering an outcome failed; retrying", "outcome", what, "error", err, "retry_in", delay)
		hostproto.Sleep(retries, delay)
	}
}

func (c *container) endStart(err error) {
	c.mu.Lock()
	span := c.startSpan
	c.startSpan = nil
	c.mu.Unlock()
	if span != nil {
		telemetry.Fail(span, err)
	}
}

func (c *container) attemptSpan(ctx context.Context, attempt string) (context.Context, trace.Span) {
	c.mu.Lock()
	t, ok := c.traces[attempt]
	delete(c.traces, attempt)
	c.mu.Unlock()
	if !ok {
		return ctx, noop.Span{}
	}
	return trace.ContextWithSpan(ctx, t.span), t.span
}

func (c *container) taskContext(ctx context.Context, task string) context.Context {
	if task == "" {
		return ctx
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.traces {
		if t.task == task {
			return trace.ContextWithSpan(ctx, t.span)
		}
	}
	return ctx
}

type cancelledAttempts struct {
	at    map[string]time.Time
	order []string
}

func (s *cancelledAttempts) add(attempt string, now time.Time) {
	if _, known := s.at[attempt]; known {
		return
	}
	for len(s.order) > 0 && (len(s.order) >= maxCancelled || now.Sub(s.at[s.order[0]]) >= cancelledRetention) {
		delete(s.at, s.order[0])
		s.order = s.order[1:]
	}
	s.at[attempt] = now
	s.order = append(s.order, attempt)
}

func (s *cancelledAttempts) has(attempt string, now time.Time) bool {
	at, known := s.at[attempt]
	return known && now.Sub(at) < cancelledRetention
}
