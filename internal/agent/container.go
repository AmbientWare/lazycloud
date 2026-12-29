package agent

import (
	"cmp"
	"context"
	"errors"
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

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

const (
	claimWaitSeconds    = 20
	completeCallTimeout = 15 * time.Second
	exitSettle          = 10 * time.Second
	stopKillSeconds     = 5
)

type containerRuntime struct {
	RunnerCommand []string                  `json:"runner_command,omitempty"`
	InProcess     bool                      `json:"in_process,omitempty"`
	Hooks         *hostproto.LifecycleHooks `json:"hooks,omitempty"`
	SecretEnv     []string                  `json:"secret_env,omitempty"`
}

func runtimeOf(spec *hostproto.StartContainer) containerRuntime {
	return containerRuntime{
		RunnerCommand: spec.GetFunction().GetRunnerCommand(),
		InProcess:     spec.GetFunction().GetInProcess(),
		Hooks:         spec.GetFunction().GetHooks(),
		SecretEnv:     slices.Sorted(maps.Keys(spec.GetSecrets())),
	}
}

type container struct {
	a              *Agent
	log            *slog.Logger
	id             string
	dir            string
	handler        string
	runtime        containerRuntime
	logs           *logBatcher[*hostproto.LogLine]
	http           *hostproto.HttpServing
	pod            *hostproto.PodProcess
	docker         bool
	checkpointable bool
	control        *http.Transport
	ports          *http.Transport
	network        networkState
	disks          diskSet
	blockVolume    atomic.Pointer[heldBlockVolume]
	blockDevice    string
	resizing       atomic.Bool
	stopGrace      time.Duration
	detached       chan struct{}

	work         context.Context
	cancelWork   context.CancelFunc
	claims       context.Context
	cancelClaims context.CancelFunc
	slotFree     chan struct{}
	gone         chan struct{}
	completions  sync.WaitGroup
	firstServed  chan struct{}
	attempts     *attempts
	served       func()

	reportMu sync.Mutex

	mu               sync.Mutex
	phase            hostproto.ContainerPhase
	exit             *hostproto.ContainerExit
	exitedAt         time.Time
	cleaned          bool
	started          bool
	stopping         bool
	failing          bool
	unreleased       bool
	heldPhase        hostproto.ContainerPhase
	grace            time.Duration
	loadFailed       *hostproto.LoadFailed
	changes          string
	wantedWorkspace  *hostproto.UpdateWorkspace
	commandExit      *int32
	restoreFailed    string
	lost             reason
	link             *link
	away             *supervisorAway
	supervisorAdmits *bool
	claiming         bool
	isBuild          bool

	startup   []*hostproto.StartupStage
	created   time.Time
	startSpan trace.Span
	traces    map[string]attemptTrace

	usage           atomic.Pointer[usageSource]
	podNetwork      atomic.Pointer[podNetwork]
	networkEndpoint atomic.Pointer[containerEndpoint]
	storage         traffic.StorageForwards
}

func dockerName(container string) string { return "lazycloud-" + container }

type attemptTrace struct {
	task        string
	span        trace.Span
	traceparent *string
}

func (a *Agent) newContainer(id, handler string, slots int, httpServing *hostproto.HttpServing, phase hostproto.ContainerPhase) *container {
	c := &container{
		a:         a,
		log:       a.log.With("container_id", id),
		heldPhase: hostproto.ContainerPhase_CONTAINER_PHASE_STARTING,
		id:        id,
		dir:       filepath.Join(a.cfg.StateDir, "containers", id),
		handler:   handler,
		attempts:  newAttempts(max(1, slots)),
		http:      httpServing,
		phase:     phase,
		traces:    make(map[string]attemptTrace),
		slotFree:  make(chan struct{}, 1),
		gone:      make(chan struct{}),
		detached:  make(chan struct{}, 1),
	}
	c.firstServed = make(chan struct{})
	c.served = sync.OnceFunc(func() { close(c.firstServed) })
	controlSocket := traffic.DialSupervisor(filepath.Join(c.linkDir(), traffic.ControlSocket), c.awaitSupervisor)
	c.control = traffic.SocketTransport(controlSocket)
	c.ports = traffic.PortTransport(controlSocket)
	c.work, c.cancelWork = context.WithCancel(a.ctx)
	c.claims, c.cancelClaims = context.WithCancel(c.work)
	c.logs = containerLogs(a.payload, id, c.log)
	if phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.cancelWork()
		close(c.gone)
	} else {
		c.goWork(c.logs.run)
	}
	return c
}

func (c *container) workspaceDir() string { return filepath.Join(c.dir, "workspace") }
func (c *container) linkDir() string      { return filepath.Join(c.a.cfg.SocketDir, c.id) }
func (c *container) dockerName() string   { return dockerName(c.id) }

func (c *container) listenLink(ctx context.Context) (*link, error) {
	return listenLink(ctx, c.linkDir(), linkInputs{
		container:   c.id,
		database:    c.pod.GetDatabaseNode() != nil,
		volumeUsage: c.blockVolumeUsage,
		log:         c.log,
		payload:     c.a.payload,
		configure:   c.configure,
		onMessage:   c.onSupervisorMessage,
		taskContext: c.taskContext,
	})
}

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
	configure.Slots = arith.ClampInt32(c.attempts.slots)
	configure.RunnerCommand = c.runtime.RunnerCommand
	configure.WorkingDirectory = containerWorkspace
	configure.InProcess = c.runtime.InProcess
	configure.Hooks = c.runtime.Hooks
	c.mu.Lock()
	configure.Changes = c.changes
	c.mu.Unlock()
	if c.http != nil {
		configure.Http = c.http
		configure.HttpSocket = containerLinkDir + "/" + traffic.HTTPSocket
	}
	return configure
}

func (c *container) snapshot() *hostproto.ContainerReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	phase, exit := c.phase, c.exit
	if c.unreleased && phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		phase, exit = c.heldPhase, nil
	}
	return &hostproto.ContainerReport{
		ContainerId:     c.id,
		Phase:           phase,
		Exit:            exit,
		ObservedAt:      timestamppb.Now(),
		RunningAttempts: c.attempts.running(),
		Startup:         slices.Clone(c.startup),
		RestoreFailed:   c.restoreFailed,
		NetworkVersion:  c.network.reportedVersion(),
		NetworkError:    c.network.reportedFailure(),
		Changes:         c.changes,
	}
}

func (c *container) addStage(kind hostproto.StartupStageKind, started, finished time.Time, cached bool) {
	c.mu.Lock()
	c.startup = append(c.startup, &hostproto.StartupStage{Kind: kind,
		StartedAt: timestamppb.New(started), FinishedAt: timestamppb.New(finished), Cached: cached})
	c.mu.Unlock()
	c.report()
}

func (c *container) startingOrBuilding() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	starting := c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING || c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_STARTING
	return starting || c.isBuild && c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
}

func (c *container) reachable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started && c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
}

// report sends what the container is now. One report at a time takes and
// queues its snapshot, so the last one the server gets is the newest.
func (c *container) report() {
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	c.a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_Container{Container: c.snapshot()}})
}

func (c *container) launch(ctx context.Context, spec *hostproto.StartContainer) {
	startCtx, span := telemetry.StartIn(c.work, c.a.tracer(), spec.GetTraceparent(), "agent.start", trace.WithAttributes(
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
		message := cmp.Or(c.lost, reasonOf(err, "the machine could not start the container"))
		c.mu.Unlock()
		c.exited(&hostproto.ContainerExit{Reason: reason, Message: string(message)})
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
		_ = h.await()
	}
	h.cancel()
}

var (
	errDatabaseOnGeneralHost  = errors.New("a database container runs only on a database host")
	errWorkloadOnDatabaseHost = errors.New("a database pool host runs managed databases' containers and nothing else")
)

func startRefusal(spec *hostproto.StartContainer, dockerRefusal string, databaseHost bool) error {
	if spec.GetPod() == nil && spec.GetFunction().GetHandler() == "" {
		return errors.New("start has neither a function handler nor a pod")
	}
	switch database := spec.GetPod().GetDatabase(); {
	case database && !databaseHost:
		return errDatabaseOnGeneralHost
	case !database && databaseHost:
		return errWorkloadOnDatabaseHost
	case database:
		if err := databaseIdentityRefusal(spec.GetPod().GetDatabaseNode()); err != nil {
			return err
		}
	}
	if spec.GetDocker() && dockerRefusal != "" {
		return errors.New(dockerRefusal)
	}
	return nil
}

func dockerRefusal(ociRuntime string, allowPrivilegedDocker bool, runtimes []string) string {
	switch {
	case ociRuntime != runtimeRunsc && !allowPrivilegedDocker:
		return fmt.Sprintf("this machine runs containers with %s, where a Docker daemon needs privilege over it; it runs containers with docker only under runsc or with -allow-privileged-docker", ociRuntime)
	case ociRuntime == runtimeRunsc && !slices.Contains(runtimes, runtimeRunscDocker):
		return fmt.Sprintf("this machine's Docker has no %s runtime, which containers with docker run under; the machine needs the current image", runtimeRunscDocker)
	}
	return ""
}

func (c *container) prepare(ctx context.Context, spec *hostproto.StartContainer) (err error) {
	if err := startRefusal(spec, c.a.dockerRefusal, c.a.cfg.DatabaseHost); err != nil {
		return err
	}
	if !c.a.cfg.DatabaseHost {
		if c.storage, err = traffic.ParseStorageForwards(spec.GetStorageEndpoints()); err != nil {
			return err
		}
	}
	pod := spec.GetPod()
	var holder *pendingHolder
	if c.onHolderNetwork() {
		holder = c.startHolderAlongside(ctx)
		defer func() { holder.settle(err) }()
	}
	var runtime string
	if spec.PythonVersion != nil {
		var err error
		if runtime, err = c.a.pythonRuntime(spec.GetPythonVersion()); err != nil {
			return err
		}
	}
	var gpus []string
	if n := int(spec.GetResources().GetGpuCount()); n > 0 {
		var err error
		if gpus, err = c.a.gpus.allocate(c.id, n); err != nil {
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

	if mountsWorkspace(spec) {
		if err := telemetry.Step(ctx, "agent.source", func(ctx context.Context) error { return c.prepareWorkspace(ctx, spec) }); err != nil {
			return failing(err, "the machine could not fetch the container's source")
		}
	}
	stageEnd := time.Now()
	c.addStage(hostproto.StartupStageKind_STARTUP_STAGE_KIND_SOURCE, imageReady, stageEnd, false)

	if pod.GetDevbox() && !slices.ContainsFunc(spec.GetDisks(), func(d *hostproto.DiskAttachment) bool { return d.GetMountPath() == "/" }) {
		return tell("a devbox needs a disk mounted at /", nil)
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
	if spec.GetBlockVolume() != nil {
		volumeStart := stageEnd
		err := telemetry.Step(ctx, "agent.block_volume", func(ctx context.Context) error {
			bind, err := c.attachBlockVolume(ctx, spec.GetBlockVolume())
			if err != nil {
				return err
			}
			diskBinds = append(diskBinds, bind)
			return nil
		})
		if err != nil {
			return failing(err, "the machine could not attach the container's volume")
		}
		stageEnd = time.Now()
		c.addStage(hostproto.StartupStageKind_STARTUP_STAGE_KIND_DISK, volumeStart, stageEnd, false)
	}

	l, err := c.listenLink(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.link = l
	c.mu.Unlock()
	if err := c.a.traffic.apply(ctx); err != nil {
		return failing(err, networkNotSetUp)
	}
	var slice string
	var binds []mount.Mount
	err = telemetry.Step(ctx, "agent.volumes", func(ctx context.Context) error {
		var err error
		slice, binds, err = c.a.volumes.mount(ctx, c, spec)
		return err
	}, attribute.Int("lazycloud.volumes", len(spec.GetVolumes())))
	if err != nil {
		return failing(err, "the machine could not mount the container's volumes")
	}
	binds = append(binds, diskBinds...)
	var restore *restorePoint
	if spec.GetRestore() != nil {
		err = telemetry.Step(ctx, "agent.restore_fetch", func(ctx context.Context) error {
			var err error
			restore, err = c.prepareRestore(ctx, spec)
			return err
		})
	} else {
		restore, err = c.prepareRestore(ctx, spec)
	}
	if err != nil {
		return failing(err, "the machine could not fetch the container's saved state")
	}
	if holder != nil {
		if err := holder.await(); err != nil {
			return err
		}
		if err := c.applyStartNetwork(ctx, pod.GetNetwork()); err != nil {
			return failing(err, networkNotSetUp)
		}
		if err := c.a.pods.attach(ctx, c); err != nil {
			return failing(err, networkNotSetUp)
		}
	}
	if err := c.confirmBlockVolume(); err != nil {
		return err
	}
	err = telemetry.Step(ctx, "agent.create", func(ctx context.Context) error {
		return c.a.createAndStart(ctx, c, spec, runtime, slice, binds, gpus, restore)
	}, attribute.Bool("lazycloud.restore", restore != nil))
	if err != nil {
		return failing(err, "the machine could not create the container")
	}
	if !c.onHolderNetwork() {
		if err := c.applyStartNetwork(ctx, pod.GetNetwork()); err != nil {
			return failing(err, networkNotSetUp)
		}
	}
	created := time.Now()
	c.mu.Lock()
	c.created = created
	c.mu.Unlock()
	c.addStage(hostproto.StartupStageKind_STARTUP_STAGE_KIND_CREATE, stageEnd, created, false)
	if holder == nil {
		if err := c.a.pods.attach(ctx, c); err != nil {
			return failing(err, networkNotSetUp)
		}
	}
	c.watchUsage(ctx)
	c.log.Info("container started",
		"image_pulled", pulled,
		"image_ms", imageReady.Sub(began).Milliseconds(),
		"start_ms", created.Sub(imageReady).Milliseconds(),
	)
	return nil
}

func (a *Agent) pythonRuntime(version string) (string, error) {
	if !filepath.IsLocal(version) || filepath.Base(version) != version {
		return "", fmt.Errorf("python version %q is not a runtime name", version)
	}
	runtime := filepath.Join(a.cfg.RuntimeDir, version)
	if info, err := os.Stat(runtime); err != nil || !info.IsDir() {
		return "", tell(reasonf("this machine has no Python %s runtime", version), fmt.Errorf("python runtime %s is not installed at %s", version, runtime))
	}
	return runtime, nil
}

func mountsWorkspace(spec *hostproto.StartContainer) bool {
	switch {
	case rootDiskHoldsWorkspace(spec):
		return false
	case rootIsReadOnly(spec):
		return true
	default:
		return !imageKeepsWorkspace(spec)
	}
}

func rootDiskHoldsWorkspace(spec *hostproto.StartContainer) bool { return spec.GetPod().GetDevbox() }

func rootIsReadOnly(spec *hostproto.StartContainer) bool { return spec.GetPod().GetDatabase() }

func imageKeepsWorkspace(spec *hostproto.StartContainer) bool {
	return spec.GetPod() != nil && spec.GetSource() == nil
}

func (c *container) prepareWorkspace(ctx context.Context, spec *hostproto.StartContainer) error {
	source := spec.GetSource()
	if source == nil && c.pod != nil {
		if err := os.MkdirAll(c.workspaceDir(), 0o755); err != nil {
			return fmt.Errorf("create workspace: %w", err)
		}
		return nil
	}
	archive, err := c.a.sources.fetch(ctx, source)
	if err != nil {
		return err
	}
	if err := extractWorkspace(archive, c.workspaceDir()); err != nil {
		return err
	}
	if spec.GetChanges() == nil {
		return nil
	}
	return c.applyChanges(ctx, source, spec.GetChanges(), nil)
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
	c.a.traffic.changed()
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

	c.mu.Lock()
	causes := exitCauses{stopping: c.stopping, commandExit: c.commandExit, lost: c.lost}
	if c.loadFailed != nil {
		causes.loadError, c.changes = c.loadFailed.GetError(), c.loadFailed.GetChanges()
	}
	c.mu.Unlock()
	if inspectErr != nil {
		c.log.Warn("reading the container's exit failed", "error", inspectErr)
	} else if state.Error != "" {
		c.log.Warn("the runtime reported an error at exit", "error", state.Error)
	}
	c.exited(exitOf(state, inspectErr, causes))
}

type exitCauses struct {
	stopping    bool
	loadError   *hostproto.RunnerError
	commandExit *int32
	lost        reason
}

func exitOf(state *containertypes.State, inspectErr error, causes exitCauses) *hostproto.ContainerExit {
	exit := &hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_CRASHED, Message: "the container exited"}
	if inspectErr != nil {
		exit.Message = "the machine could not read how the container exited"
	} else {
		exit.ExitCode = arith.ClampInt32(state.ExitCode)
	}
	switch {
	case causes.stopping:
		exit.Reason, exit.Message = hostproto.ExitReason_EXIT_REASON_STOPPED, "the container was stopped"
	case causes.loadError != nil:
		exit.Reason = hostproto.ExitReason_EXIT_REASON_LOAD_ERROR
		exit.Error = causes.loadError
		exit.Message = causes.loadError.GetMessage()
	case inspectErr == nil && state.OOMKilled:
		exit.Reason, exit.Message = hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY, "the container ran out of memory"
	case causes.commandExit != nil:
		exit.Reason = hostproto.ExitReason_EXIT_REASON_EXITED
		exit.ExitCode = *causes.commandExit
		exit.Message = fmt.Sprintf("the command exited with code %d", *causes.commandExit)
	case causes.lost != "":
		exit.Reason, exit.Message = hostproto.ExitReason_EXIT_REASON_LOST, string(causes.lost)
	}
	return exit
}

func (c *container) exited(exit *hostproto.ContainerExit) {
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	c.heldPhase = c.phase
	c.phase = hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
	c.exit = exit
	c.exitedAt = time.Now()
	unreleased := c.unreleased
	c.attempts.clear()
	l := c.link
	span := c.startSpan
	c.startSpan = nil
	for attempt, t := range c.traces {
		t.span.SetStatus(otelcodes.Error, "the container exited")
		t.span.End()
		delete(c.traces, attempt)
	}
	c.mu.Unlock()
	c.a.gpus.release(c.id)
	if span != nil {
		span.SetStatus(otelcodes.Error, "exited before it was ready: "+exit.GetMessage())
		span.End()
	}
	c.a.goOwned(func(ctx context.Context) { c.a.layers.release(ctx, c.log, c.id) })
	c.cancelWork()
	c.a.traffic.changed()
	c.a.pods.detach(c)
	if l != nil {
		l.close(0)
	}
	c.log.Info("container exited", "reason", exit.GetReason(), "message", exit.GetMessage())
	if unreleased {
		c.a.goOwned(c.releaseBeforeExitReport)
		return
	}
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
	c.control.CloseIdleConnections()
	c.ports.CloseIdleConnections()
	if err := c.a.removeContainer(ctx, c.dockerName()); err != nil {
		c.log.Warn("removing docker container failed", "error", err)
	}
	c.a.volumes.release(ctx, c.id)
	if c.onHolderNetwork() {
		if err := c.a.removeContainer(ctx, c.holderName()); err != nil {
			c.log.Warn("removing the network holder failed", "error", err)
		}
	}
	c.a.requestRelease()
	if err := os.RemoveAll(c.dir); err != nil {
		c.log.Warn("removing container directory failed", "dir", c.dir, "error", err)
	}
	if err := removeLinkDir(c.linkDir()); err != nil {
		c.log.Warn("removing link directory failed", "dir", c.linkDir(), "error", err)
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

func (c *container) fail(ctx context.Context, why reason) {
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	c.lost = cmp.Or(c.lost, why)
	started := c.started
	drain := started && c.stopGrace > 0 && c.link != nil
	draining := c.failing
	c.failing = c.failing || drain
	c.mu.Unlock()
	if !started {
		c.cancelWork()
	}
	if drain {
		if !draining {
			c.a.goOwned(func(ctx context.Context) { c.drainThenStop(ctx, c.stopGrace) })
		}
		return
	}
	if err := c.a.stopDocker(ctx, c.dockerName(), int(c.stopGrace.Seconds())); err != nil {
		c.log.Warn("stopping a failed container failed", "error", err)
	}
}

func (c *container) hasExited() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
}

func (c *container) goWork(fn func(context.Context)) {
	c.a.work.Go(func() { fn(c.work) })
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
	c.grace = max(grace, c.stopGrace)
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
	grace := c.grace
	c.mu.Unlock()
	c.drainThenStop(ctx, grace)
}

func (c *container) drainThenStop(ctx context.Context, grace time.Duration) {
	c.mu.Lock()
	l := c.link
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
		c.loadFailed = body.LoadFailed
		c.mu.Unlock()
		c.log.Warn("handler failed to load", "type", body.LoadFailed.GetError().GetType(), "message", body.LoadFailed.GetError().GetMessage())
	case *hostproto.SupervisorMessage_Starting:
		c.attempts.setStarting(int(body.Starting.GetSlots()))
		c.signalSlotFree()
	case *hostproto.SupervisorMessage_Finished:
		c.onFinished(body.Finished)
	case *hostproto.SupervisorMessage_CommandExited:
		c.onCommandExited(body.CommandExited)
	case *hostproto.SupervisorMessage_Unhealthy:
		c.onUnhealthy(body.Unhealthy)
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

func (c *container) onUnhealthy(unhealthy *hostproto.Unhealthy) {
	c.mu.Lock()
	changed := c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_EXITED && c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_UNHEALTHY
	if changed {
		c.phase = hostproto.ContainerPhase_CONTAINER_PHASE_UNHEALTHY
	}
	c.mu.Unlock()
	if changed {
		c.log.Warn("container is unhealthy", "message", unhealthy.GetMessage())
		c.report()
	}
}

func (c *container) onReady(ctx context.Context, ready *hostproto.SlotsReady) {
	c.mu.Lock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		c.mu.Unlock()
		return
	}
	now := time.Now()
	uncancelled := c.attempts.reconcile(ready, c.link.unreadAttempts(), now)
	running := len(c.attempts.running())
	changed := c.phase != hostproto.ContainerPhase_CONTAINER_PHASE_READY
	c.phase, c.supervisorAdmits = hostproto.ContainerPhase_CONTAINER_PHASE_READY, new(ready.GetAdmits())
	if c.away != nil && c.away.linkStopped && c.away.err == nil {
		close(c.away.back)
		c.away = nil
	}
	var span trace.Span
	if changed && !c.created.IsZero() {
		c.startup = append(c.startup, &hostproto.StartupStage{Kind: hostproto.StartupStageKind_STARTUP_STAGE_KIND_RUNTIME,
			StartedAt: timestamppb.New(c.created), FinishedAt: timestamppb.New(now)})
		span, c.startSpan = c.startSpan, nil
	}
	for _, attempt := range uncancelled {
		c.link.enqueue(cancelSlot(attempt))
	}
	startClaims := !c.claiming && !c.stopping && c.http == nil && c.pod == nil
	c.claiming = c.claiming || startClaims
	created := c.created
	c.mu.Unlock()
	c.a.traffic.changed()
	if span != nil {
		_, runtime := telemetry.Start(trace.ContextWithSpan(ctx, span), "agent.runtime", trace.WithTimestamp(created))
		runtime.End()
		span.End()
	}
	c.signalSlotFree()
	if changed {
		c.log.Info("container ready", "running", running)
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

func (c *container) claimLoop(ctx context.Context) {
	retry := hostproto.NewBackoff(callRetryFirst, callRetryLimit)
	for ctx.Err() == nil {
		free := c.attempts.free()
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
			MaxTasks:    arith.ClampInt32(free),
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
			c.dispatch(task) //nolint:contextcheck // an attempt outlives the claims that brought it
		}
	}
}

func (c *container) dispatch(task *hostproto.ClaimedTask) {
	if c.runClaimed(task) {
		c.a.traffic.changed()
	}
}

func (c *container) runClaimed(task *hostproto.ClaimedTask) (traced bool) {
	attempt := task.GetAttemptId()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		return false
	}
	if !c.attempts.claim(attempt, time.Now()) {
		c.log.Info("dropping claimed attempt that was already cancelled", "attempt_id", attempt)
		return false
	}
	ctx, span := telemetry.StartIn(c.work, c.a.tracer(), task.GetTraceparent(), "attempt", trace.WithAttributes(
		telemetry.Task(task.GetTaskId()), attribute.String("lazycloud."+telemetry.KeyAttempt, attempt),
		telemetry.Container(c.id), telemetry.Host(c.a.identity.HostID)))
	c.traces[attempt] = attemptTrace{task: task.GetTaskId(), span: span, traceparent: telemetry.StoredTraceParent(ctx)}
	c.link.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Run{Run: &hostproto.RunAttempt{
		TaskId:        task.GetTaskId(),
		AttemptId:     attempt,
		Input:         task.GetInput(),
		Deadline:      task.GetDeadline(),
		AttemptNumber: task.GetAttemptNumber(),
		MaxAttempts:   task.GetMaxAttempts(),
		RetryOnError:  task.GetRetryOnError(),
		RootTaskId:    task.GetRootTaskId(),
		ParentTaskId:  task.GetParentTaskId(),
		Dependencies:  task.GetDependencies(),
	}}})
	return c.traces[attempt].traceparent != nil
}

func cancelSlot(attempt string) *hostproto.SupervisorCommand {
	return &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Cancel{Cancel: &hostproto.CancelSlot{AttemptId: attempt}}}
}

func (c *container) cancelAttempt(attempt string) {
	c.mu.Lock()
	c.attempts.cancel(attempt, time.Now())
	if t, ok := c.traces[attempt]; ok {
		t.span.SetStatus(otelcodes.Error, "cancelled")
		t.span.End()
		delete(c.traces, attempt)
	}
	l := c.link
	c.mu.Unlock()
	c.signalSlotFree()
	if l != nil {
		l.enqueue(cancelSlot(attempt))
	}
}

func (c *container) onFinished(finished *hostproto.AttemptFinished) {
	attempt := finished.GetAttemptId()
	if !c.attempts.finish(attempt) {
		c.signalSlotFree()
		c.log.Debug("ignoring outcome for an attempt that awaits none", "attempt_id", attempt)
		return
	}
	c.served()
	seq := c.logs.mark()
	c.completions.Add(1)
	c.goWork(func(ctx context.Context) {
		defer c.completions.Done()
		c.complete(ctx, seq, finished)
		c.attempts.done(attempt)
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
	case *hostproto.AttemptFinished_Unstarted:
		request.Outcome = &hostproto.CompleteTaskRequest_Unstarted{Unstarted: outcome.Unstarted}
	default:
		c.log.Error("attempt finished without an outcome", "attempt_id", finished.GetAttemptId())
		return
	}
	ctx, span := c.attemptSpan(ctx, finished.GetAttemptId())
	defer span.End()
	deliverOutcome(ctx, c.a.drain, c.log.With("attempt_id", finished.GetAttemptId()), "task", completeCallTimeout, func(ctx context.Context) error {
		_, err := c.a.payload.CompleteTask(ctx, request)
		return err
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
