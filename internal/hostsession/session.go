package hostsession

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/runtimes"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	// inboxSize bounds host messages read ahead of processing. A full inbox
	// stops reading, and gRPC flow control then slows the host.
	inboxSize        = 32
	defaultStopGrace = 10 * time.Second
	maxStopGrace     = 24 * time.Hour
)

type session struct {
	server       *Server
	stream       grpc.BidiStreamingServer[hostproto.HostMessage, hostproto.ServerMessage]
	host         compute.HostID
	opened       time.Time
	sent         map[string]bool
	grants       map[identity.WorkspaceID]*hostGrant
	layers       map[string]layerGrant
	layersListed bool
	live         map[execution.ContainerID]bool
	networks     map[execution.ContainerID]int32
	names        *hostproto.InternalNetworks
	namesStale   bool
	reserve      *reserveAttempt
	builds       watch
	platform     platformState
	replicas     watch
	region       string
	again        chan struct{}
	starts       map[execution.ContainerID]*pendingStart
	databaseHost bool
	resizes      map[string]*volumeResize
}

const anyPayload = ""

type watch struct {
	keys   []string
	wake   <-chan struct{}
	cancel func()
}

func (w *watch) set(listener *database.Listener, keys ...string) (heldWake bool) {
	if slices.Equal(keys, w.keys) {
		return false
	}
	cancel, wake := w.cancel, w.wake
	w.keys, w.wake, w.cancel = keys, nil, nil
	if len(keys) > 0 {
		w.wake, w.cancel = listener.Subscribe(database.ChannelImageBuild, keys...)
	}
	if cancel == nil {
		return false
	}
	cancel()
	select {
	case <-wake:
		return true
	default:
		return false
	}
}

func (sess *session) recordNetwork(ctx context.Context, container execution.ContainerID, report *hostproto.ContainerReport) error {
	version := report.GetNetworkVersion()
	if version <= sess.networks[container] {
		return nil
	}
	if err := sess.server.execution.NetworkApplied(ctx, sess.host, container, version, report.GetNetworkError()); err != nil {
		return err
	}
	sess.networks[container] = version
	return nil
}

// Session serves a host's control stream. Hello opens a session epoch and
// reconciles the host's containers. The session then sends the commands
// durable state implies whenever the host is woken, applies container
// reports, and touches the host every TouchInterval. It ends when a newer
// session supersedes it, the host disconnects or the server shuts down.
func (s *Server) Session(stream grpc.BidiStreamingServer[hostproto.HostMessage, hostproto.ServerMessage]) error {
	ctx := stream.Context()
	host := hostFrom(ctx)
	first, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("receive hello: %w", err)
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first message must be Hello")
	}
	if max(len(hello.GetPlatformImages()), len(hello.GetRunningPlatformImages())) > maxHelloPlatformImages {
		return status.Errorf(codes.InvalidArgument, "a host names at most %d platform images and %d running copies", maxHelloPlatformImages, maxHelloPlatformImages)
	}
	reports := make([]execution.ContainerReport, 0, len(hello.GetContainers()))
	for _, c := range hello.GetContainers() {
		report, err := reportIn(c)
		if err != nil {
			return err
		}
		reports = append(reports, report)
	}

	wake, unsubscribe := s.listener.Subscribe(database.ChannelHost, host.String())
	defer unsubscribe()
	podNames, unsubscribePodNames := s.listener.Subscribe(database.ChannelPodNames, host.String())
	defer unsubscribePodNames()
	epoch, err := s.compute.OpenSession(ctx, host, sessionOpenIn(hello))
	if err != nil {
		return s.grpcError(ctx, err)
	}
	sess := &session{server: s, stream: stream, host: host, opened: time.Now(), again: make(chan struct{}, 1), sent: map[string]bool{}, live: map[execution.ContainerID]bool{},
		networks: map[execution.ContainerID]int32{}, grants: map[identity.WorkspaceID]*hostGrant{}, layers: map[string]layerGrant{},
		platform: platformState{
			named:   slices.Compact(slices.Sorted(slices.Values(hello.GetPlatformImages()))),
			running: slices.Compact(slices.Sorted(slices.Values(hello.GetRunningPlatformImages()))),
			granted: map[string]layerGrant{}, failed: map[string]platformFailure{},
		},
		starts: map[execution.ContainerID]*pendingStart{}, namesStale: true,
		databaseHost: hello.GetDatabaseHost(), resizes: map[string]*volumeResize{}}
	defer sess.builds.set(s.listener)
	defer sess.replicas.set(s.listener)
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		sess.endStarts(ctx, nil)
	}()
	for _, r := range reports {
		sess.observe(r)
	}
	if err := sess.offerUpdate(ctx); err != nil {
		return err
	}
	actions, err := s.execution.ReconcileHost(ctx, host, reports)
	if err != nil {
		return s.grpcError(ctx, err)
	}
	for _, c := range hello.GetContainers() {
		s.recordStartup(ctx, host, c)
	}
	if err := sess.sendActions(actions); err != nil {
		return err
	}
	if err := sess.sync(ctx); err != nil {
		return err
	}

	inbox := make(chan *hostproto.HostMessage, inboxSize)
	received := make(chan error, 1)
	// Recv unblocks when the RPC ends, which happens once this handler
	// returns.
	s.receivers.Go(func() { hostproto.Pump(ctx, stream.Recv, inbox, received) })

	touched := func() error {
		current, err := s.compute.Touch(ctx, host, epoch)
		if err != nil {
			return s.grpcError(ctx, err)
		}
		if !current {
			return status.Error(codes.Aborted, "a newer session replaced this one")
		}
		return nil
	}
	touch := time.NewTicker(s.config.TouchInterval)
	defer touch.Stop()
	for {
		select {
		case <-s.lifetime.Done():
			return status.Error(codes.Unavailable, "the server is shutting down")
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case err := <-received:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("receive: %w", err)
		case msg := <-inbox:
			if err := sess.handle(ctx, msg); err != nil {
				return err
			}
			continue
		case <-podNames:
			sess.namesStale = true
		case <-sess.builds.wake:
		case <-sess.again:
		case <-sess.replicas.wake:
			if !sess.outdateUnconfirmed() {
				continue
			}
		case <-wake:
			if err := touched(); err != nil {
				return err
			}
		case <-touch.C:
			if err := touched(); err != nil {
				return err
			}
			if err := sess.offerUpdate(ctx); err != nil {
				return err
			}
			sess.namesStale = true
		}
		// An Ack that has already arrived settles its grant before sync
		// would send it again.
		for queued := len(inbox); queued > 0; queued-- {
			if err := sess.handle(ctx, <-inbox); err != nil {
				return err
			}
		}
		if err := sess.sync(ctx); err != nil {
			return err
		}
	}
}

func (sess *session) handle(ctx context.Context, msg *hostproto.HostMessage) error {
	switch body := msg.GetBody().(type) {
	case *hostproto.HostMessage_Container:
		report, err := reportIn(body.Container)
		if err != nil {
			return err
		}
		sess.observe(report)
		actions, err := sess.server.execution.ApplyReport(ctx, sess.host, report)
		if err != nil {
			return sess.server.grpcError(ctx, err)
		}
		sess.server.recordStartup(ctx, sess.host, body.Container)
		if err := sess.recordNetwork(ctx, report.Container, body.Container); err != nil {
			return sess.server.grpcError(ctx, err)
		}
		if failed := body.Container.GetRestoreFailed(); failed != "" {
			if snapshot, err := uuid.Parse(failed); err == nil {
				if err := sess.server.execution.RestoreFailed(ctx, snapshot, "the host started the container cold"); err != nil {
					return sess.server.grpcError(ctx, err)
				}
			}
		}
		return sess.sendActions(actions)
	case *hostproto.HostMessage_PodConnections:
		containers := make([]execution.ContainerID, 0, len(body.PodConnections.GetContainerIds()))
		for _, raw := range body.PodConnections.GetContainerIds() {
			id, err := uuid.Parse(raw)
			if err != nil {
				return status.Error(codes.InvalidArgument, "a pod connection names no container")
			}
			containers = append(containers, execution.ContainerID(id))
		}
		if err := sess.server.execution.HoldPodConnections(ctx, sess.host, containers); err != nil {
			return sess.server.grpcError(ctx, err)
		}
		return nil
	case *hostproto.HostMessage_Metrics:
		sess.server.offerMetrics(sess.host, body.Metrics)
		sess.server.offerEgress(sess.host, body.Metrics.GetEgress())
		return nil
	case *hostproto.HostMessage_Interruption:
		at := time.Now()
		if body.Interruption.GetReclaimAt() != nil {
			at = body.Interruption.GetReclaimAt().AsTime()
		}
		if err := sess.server.compute.ReportInterruption(ctx, sess.host, body.Interruption.GetReason(), at); err != nil {
			return sess.server.grpcError(ctx, err)
		}
		return nil
	case *hostproto.HostMessage_ReserveReady:
		return sess.answerReserve(ctx, body.ReserveReady)
	case *hostproto.HostMessage_StartupTrace:
		sess.recordTrace(ctx, body.StartupTrace)
		return nil
	case *hostproto.HostMessage_VolumeTrace:
		sess.recordVolumeTrace(ctx, body.VolumeTrace)
		return nil
	case *hostproto.HostMessage_Traces:
		sess.server.config.Traces.Offer(sess.host.String(), body.Traces.GetOtlp())
		return nil
	case *hostproto.HostMessage_Ack:
		sess.grantAcked(body.Ack.GetCommandId())
		sess.resizeAcked(body.Ack.GetCommandId())
		return nil
	case *hostproto.HostMessage_Hello:
		return status.Error(codes.InvalidArgument, "Hello is only the first message")
	}
	return status.Error(codes.InvalidArgument, "empty host message")
}

type syncCache struct {
	pulls        map[pullKey]pulled
	layers       map[string]issuedLayers
	traces       map[traceKey]startTrace
	volumeTraces map[uuid.UUID]*hostproto.VolumeTrace
	volumePeers  map[identity.WorkspaceID][]string
	started      []string
	waits        map[string]bool
}

func (sess *session) sync(ctx context.Context) error {
	return telemetry.Step(ctx, "hostsession.sync", sess.syncCommands, telemetry.Host(sess.host.String()))
}

func (sess *session) syncCommands(ctx context.Context) error {
	commands, err := sess.server.execution.HostCommands(ctx, sess.host)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	derived := map[string]bool{}
	cache := &syncCache{
		pulls: map[pullKey]pulled{}, layers: map[string]issuedLayers{}, traces: map[traceKey]startTrace{},
		volumeTraces: map[uuid.UUID]*hostproto.VolumeTrace{}, volumePeers: map[identity.WorkspaceID][]string{},
		waits: map[string]bool{},
	}
	if err := sess.syncPlatform(ctx, cache); err != nil {
		return err
	}
	var references []string
	for _, start := range commands.Start {
		if !sess.sent["start:"+start.Container.String()] {
			if pull, err := sess.imagePull(sess.startContext(ctx, start), cache, start); err == nil {
				references = append(references, pull.Reference)
			}
		}
	}
	sess.signLayers(ctx, cache, references)
	starting := map[execution.ContainerID]bool{}
	for _, start := range commands.Start {
		id := "start:" + start.Container.String()
		if !sess.sent[id] {
			starting[start.Container] = true
			waiting, err := sess.sendStart(ctx, cache, id, start)
			if err != nil {
				return err
			}
			derived[id] = !waiting
		} else {
			derived[id] = true
		}
	}
	sess.endStarts(ctx, starting)
	sess.namesStale = sess.namesStale || len(starting) > 0
	if sess.builds.set(sess.server.listener, slices.Sorted(maps.Keys(cache.waits))...) {
		select {
		case sess.again <- struct{}{}:
		default:
		}
	}
	if err := sess.server.images.RecordUses(ctx, cache.started); err != nil {
		return sess.server.grpcError(ctx, err)
	}
	if err := sess.syncBuilds(ctx, derived); err != nil {
		return err
	}
	for _, stop := range commands.Stop {
		id := "stop:" + stop.Container.String()
		derived[id] = true
		if !sess.sent[id] {
			if err := sess.send(stopMessage(id, stop.Container, cmp.Or(stop.Grace, defaultStopGrace))); err != nil {
				return err
			}
		}
	}
	for _, cancel := range commands.Cancel {
		id := "cancel:" + cancel.Attempt.String()
		derived[id] = true
		if !sess.sent[id] {
			if err := sess.send(cancelMessage(id, cancel)); err != nil {
				return err
			}
		}
	}
	if err := sess.syncWorkloads(ctx, commands, derived); err != nil {
		return err
	}
	if err := sess.syncStopped(ctx, derived); err != nil {
		return err
	}
	sess.sent = derived
	if err := sess.syncInternal(ctx); err != nil {
		return err
	}
	if err := sess.syncReserve(ctx); err != nil {
		return err
	}
	if err := sess.refreshGrants(ctx); err != nil {
		return err
	}
	if err := sess.syncBlockVolumes(ctx); err != nil {
		return err
	}
	if err := sess.refreshLayers(ctx, cache); err != nil {
		return err
	}
	return nil
}

func (sess *session) sendStart(ctx context.Context, cache *syncCache, id string, start execution.StartCommand) (bool, error) {
	ctx = sess.startContext(ctx, start)
	msg, grant, err := sess.startMessage(ctx, cache, id, start)
	var building *images.BuildWaitError
	var converting *images.PlatformWaitError
	switch {
	case errors.As(err, &building):
		sess.waiting(ctx, start.Container, "build", building.Traceparent)
		cache.waits[building.Build.String()] = true
		return true, nil
	case errors.As(err, &converting):
		sess.waiting(ctx, start.Container, "platform_conversion", converting.Traceparent)
		sess.server.convertPlatform(converting.Reference, converting.Architecture, telemetry.TraceParentOf(ctx)) //nolint:contextcheck // Conversions run under the server's lifetime.
		cache.waits[images.PlatformConverted] = true
		return true, nil
	case errors.Is(err, images.ErrNotReady) || errors.Is(err, images.ErrNotConverted):
		sess.waiting(ctx, start.Container, "image", "")
		return true, nil
	}
	if err == nil && usesWorkspaceBucket(msg.GetStart()) {
		var refused *storageRefusal
		if err = sess.ensureGrant(ctx, start.Workspace); err != nil && !errors.As(err, &refused) {
			return false, err
		}
	}
	if reason, failed := startFailure(err); failed {
		sess.server.logger.WarnContext(ctx, "container cannot start", "host", sess.host.String(), "container", start.Container.String(), "error", err)
		sess.endStart(ctx, start.Container, reason, startDone)
		return false, sess.server.grpcError(ctx, sess.server.execution.StartFailed(ctx, sess.host, start.Container, reason))
	}
	if err != nil {
		return false, sess.server.grpcError(ctx, err)
	}
	image := msg.GetStart().GetImage()
	recorded, err := sess.server.execution.RecordImageReference(ctx, sess.host, start.Container, image)
	if err != nil {
		return false, sess.server.grpcError(ctx, err)
	}
	if !recorded {
		sess.endStart(ctx, start.Container, "", startDropped)
		return false, nil
	}
	msg.GetStart().Traceparent = telemetry.TraceParentOf(ctx)
	if err := sess.send(msg); err != nil {
		return false, err
	}
	sess.endStart(ctx, start.Container, "", startDone)
	sess.live[start.Container] = true
	sess.layers[image] = grant
	cache.started = append(cache.started, image)
	return false, nil
}

func (sess *session) observe(report execution.ContainerReport) {
	if report.Phase == execution.ReportExited {
		delete(sess.live, report.Container)
		return
	}
	sess.live[report.Container] = true
}

func (sess *session) syncStopped(ctx context.Context, derived map[string]bool) error {
	ids := make([]execution.ContainerID, 0, len(sess.live))
	for id := range sess.live {
		ids = append(ids, id)
	}
	stopped, err := sess.server.execution.StoppedAmong(ctx, ids)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	for _, container := range stopped {
		id := "stop:" + container.String()
		derived[id] = true
		if !sess.sent[id] {
			if err := sess.send(stopMessage(id, container, defaultStopGrace)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (sess *session) sendActions(actions execution.ReportActions) error {
	for _, container := range actions.Stop {
		if err := sess.send(stopMessage("stop:"+container.String(), container, defaultStopGrace)); err != nil {
			return err
		}
	}
	for _, cancel := range actions.Cancel {
		if err := sess.send(cancelMessage("cancel:"+cancel.Attempt.String(), cancel)); err != nil {
			return err
		}
	}
	return nil
}

func (sess *session) send(msg *hostproto.ServerMessage) error {
	if err := sess.stream.Send(msg); err != nil {
		return fmt.Errorf("send command %s: %w", msg.GetCommandId(), err)
	}
	sess.sent[msg.GetCommandId()] = true
	return nil
}

func (sess *session) startMessage(ctx context.Context, cache *syncCache, id string, start execution.StartCommand) (*hostproto.ServerMessage, layerGrant, error) {
	s := sess.server
	if err := databaseStartRefusal(start); err != nil {
		return nil, layerGrant{}, err
	}
	image, err := sess.imagePull(ctx, cache, start)
	if err != nil {
		return nil, layerGrant{}, err
	}
	layers, grant, err := sess.grantLayers(ctx, cache, image.Reference)
	if err != nil {
		return nil, layerGrant{}, err
	}
	var source, changes *hostproto.Source
	var blockVolume *hostproto.BlockVolumeMount
	podOfPublishedFilesystem := start.Spec.Pod != nil && image.Filesystem
	if isDatabase(start.Spec) {
		if d := start.Spec.Pod.Database; d != nil && d.Durable {
			blockVolume = &hostproto.BlockVolumeMount{MountPath: databases.VolumeMount}
			if on := start.Database; on != nil {
				if limit, known := s.compute.DatabaseIOMax(on.HostType, d.Size, on.Volume); known {
					blockVolume.IoMax = &hostproto.IOMax{Iops: limit.IOPS, BytesPerSecond: limit.BytesPerSecond}
				}
			}
		}
	} else if !podOfPublishedFilesystem {
		var err error
		if source, err = s.storage.HostSource(ctx, start.Workspace, start.Source); err != nil {
			return nil, layerGrant{}, err
		}
		if start.Changes != nil {
			if changes, err = s.storage.HostSource(ctx, start.Workspace, *start.Changes); err != nil {
				return nil, layerGrant{}, err
			}
		}
	}
	env := map[string]string{}
	if start.Spec.Environment != nil {
		env = *start.Spec.Environment
	}
	names := pick.Value(start.Spec.Secrets)
	resolved, err := s.config.Secrets.Resolve(ctx, start.Workspace, secrets.Used(start.Spec))
	if err != nil {
		return nil, layerGrant{}, err
	}
	secretValues := make(map[string]string, len(names))
	for _, name := range names {
		secretValues[name] = resolved[name]
	}
	volumes, err := s.volumeMounts(ctx, start, resolved)
	if err != nil {
		return nil, layerGrant{}, err
	}
	var diskLimit int64
	if start.Spec.Resources.DiskMib != nil {
		diskLimit = int64(*start.Spec.Resources.DiskMib) << 20
	}
	trace := s.startTrace(ctx, cache, start.Workspace, image.Reference)
	workspaceStorage, err := s.storage.WorkspaceEndpoints(ctx, start.Workspace)
	if err != nil {
		return nil, layerGrant{}, err
	}
	checkpointable := execution.Checkpointable(start.Kind, start.Purpose, start.Spec)
	var restore *hostproto.SnapshotRestore
	if checkpointable {
		if restore, err = s.restoreOut(ctx, start.Container); err != nil {
			return nil, layerGrant{}, err
		}
	}
	var function *hostproto.FunctionWorkload
	var pod *hostproto.PodWorkload
	var http *hostproto.HttpServing
	if start.Spec.Pod != nil || start.Purpose == execution.PurposeShell {
		if pod, err = s.podWorkload(ctx, start); err != nil {
			return nil, layerGrant{}, err
		}
	} else {
		if function, err = FunctionWorkload(start.Spec, start.Slots); err != nil {
			return nil, layerGrant{}, err
		}
		http = HTTPServing(start.Spec)
	}
	return &hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_Start{Start: &hostproto.StartContainer{
		ContainerId:   start.Container.String(),
		Image:         image.Reference,
		ImageAuth:     registryAuthOut(image.Auth),
		ImagePlatform: image.Platform,
		PythonVersion: (*string)(start.Spec.Image.PythonVersion),
		Source:        source,
		Changes:       changes,
		Resources: &hostproto.Resources{
			CpuMillis: int64(start.CPUMillis), MemoryBytes: start.MemoryBytes, MountReserveBytes: start.MountReserveBytes,
			CpuLimitMillis: int64(start.CPULimitMillis), MemoryLimitBytes: start.MemoryLimitBytes,
			DiskLimitBytes: diskLimit,
			GpuCount:       gpusOf(start.Spec.Resources),
		},
		Function:         function,
		Pod:              pod,
		Docker:           execution.DockerEnabled(start.Spec),
		Restore:          restore,
		Checkpointable:   checkpointable,
		Disks:            disksOut(start.Spec),
		BlockVolume:      blockVolume,
		Http:             http,
		Environment:      env,
		Volumes:          volumes,
		Secrets:          secretValues,
		Workspace:        start.WorkspaceName,
		Layers:           layers,
		Prefetch:         trace.prefetch,
		RecordTrace:      trace.record,
		VolumeTrace:      s.volumeTrace(ctx, cache, start, volumes),
		VolumePeers:      sess.volumePeers(ctx, cache, start, volumes),
		StorageEndpoints: slices.Compact(slices.Sorted(slices.Values(slices.Concat(s.platformStorage, workspaceStorage)))),
	}}}, grant, nil
}

func FunctionWorkload(spec apitypes.WorkloadSpec, slots int) (*hostproto.FunctionWorkload, error) {
	runtime, err := runtimes.Of(pick.Value(spec.Runtime))
	if err != nil {
		return nil, err
	}
	return &hostproto.FunctionWorkload{
		Handler:       pick.Value(spec.Handler),
		RunnerCommand: runtime.Command(),
		Slots:         arith.ClampInt32(slots),
		InProcess:     pick.Value(spec.InProcess),
		Hooks:         hooksOut(spec.LifecycleHooks),
	}, nil
}

func hooksOut(h *apitypes.LifecycleHooks) *hostproto.LifecycleHooks {
	if h == nil {
		return &hostproto.LifecycleHooks{}
	}
	refs := func(r *apitypes.HookReferences) []string {
		if r == nil {
			return nil
		}
		return *r
	}
	return &hostproto.LifecycleHooks{
		OnStart: refs(h.OnStart), OnRunning: refs(h.OnRunning), OnSuccess: refs(h.OnSuccess),
		OnError: refs(h.OnError), OnRetry: refs(h.OnRetry), OnFailure: refs(h.OnFailure), OnFinish: refs(h.OnFinish),
		OnStop: refs(h.OnStop),
	}
}

func stopMessage(id string, container execution.ContainerID, grace time.Duration) *hostproto.ServerMessage {
	seconds := int32(min(grace, maxStopGrace).Seconds())
	return &hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_Stop{Stop: &hostproto.StopContainer{
		ContainerId: container.String(), GraceSeconds: seconds,
	}}}
}

func HTTPServing(spec apitypes.WorkloadSpec) *hostproto.HttpServing {
	if spec.Http == nil {
		return nil
	}
	concurrency := 1
	if spec.Concurrency != nil {
		concurrency = *spec.Concurrency
	}
	kind := hostproto.HttpKind_HTTP_KIND_ENDPOINT
	switch spec.Http.Kind {
	case apitypes.HttpKindWeb:
		kind = hostproto.HttpKind_HTTP_KIND_WEB
	case apitypes.HttpKindRealtime:
		kind = hostproto.HttpKind_HTTP_KIND_REALTIME
	case apitypes.HttpKindEndpoint:
	}
	return &hostproto.HttpServing{Kind: kind, Concurrency: int32(concurrency)}
}

func cancelMessage(id string, cancel execution.CancelCommand) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_Cancel{Cancel: &hostproto.CancelAttempt{
		ContainerId: cancel.Container.String(), AttemptId: cancel.Attempt.String(),
	}}}
}

func reportIn(c *hostproto.ContainerReport) (execution.ContainerReport, error) {
	container, err := parseContainer(c.GetContainerId())
	if err != nil {
		return execution.ContainerReport{}, err
	}
	if c.GetObservedAt() == nil {
		return execution.ContainerReport{}, status.Error(codes.InvalidArgument, "a container report needs observed_at")
	}
	report := execution.ContainerReport{Container: container, ObservedAt: c.GetObservedAt().AsTime()}
	if c.GetChanges() != "" {
		changes, err := storage.ParseDigest(c.GetChanges())
		if err != nil {
			return execution.ContainerReport{}, status.Error(codes.InvalidArgument, "a container report's changes are not a SHA-256")
		}
		report.Changes = &changes
	}
	switch c.GetPhase() {
	case hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING:
		report.Phase = execution.ReportPreparing
	case hostproto.ContainerPhase_CONTAINER_PHASE_STARTING:
		report.Phase = execution.ReportStarting
	case hostproto.ContainerPhase_CONTAINER_PHASE_READY:
		report.Phase = execution.ReportReady
	case hostproto.ContainerPhase_CONTAINER_PHASE_EXITED:
		report.Phase = execution.ReportExited
		exit := exitIn(c.GetExit())
		report.Exit = &exit
	case hostproto.ContainerPhase_CONTAINER_PHASE_WAITING_FOR_VOLUME:
		report.Phase = execution.ReportWaitingForVolume
	case hostproto.ContainerPhase_CONTAINER_PHASE_UNHEALTHY:
		report.Phase = execution.ReportUnhealthy
	case hostproto.ContainerPhase_CONTAINER_PHASE_UNSPECIFIED:
		return execution.ContainerReport{}, status.Error(codes.InvalidArgument, "a container report needs a phase")
	}
	for _, a := range c.GetRunningAttempts() {
		id, err := uuid.Parse(a)
		if err != nil {
			return execution.ContainerReport{}, status.Error(codes.InvalidArgument, "running_attempts holds a non-UUID")
		}
		report.Running = append(report.Running, execution.AttemptID(id))
	}
	return report, nil
}

func exitIn(e *hostproto.ContainerExit) execution.ContainerExit {
	message := e.GetMessage()
	if e.GetExitCode() != 0 && e.GetReason() == hostproto.ExitReason_EXIT_REASON_CRASHED {
		message = fmt.Sprintf("exit code %d: %s", e.GetExitCode(), message)
	}
	exit := execution.ContainerExit{Message: message}
	switch e.GetReason() {
	case hostproto.ExitReason_EXIT_REASON_STOPPED:
		exit.Reason = execution.StopRequested
	case hostproto.ExitReason_EXIT_REASON_LOAD_ERROR:
		exit.Reason = execution.StopLoadError
		exit.LoadError = &execution.Failure{
			Kind: execution.FailureLoadError, Type: e.GetError().GetType(),
			Message: e.GetError().GetMessage(), Traceback: e.GetError().GetTraceback(),
		}
		if exit.LoadError.Message == "" {
			exit.LoadError.Message = message
		}
	case hostproto.ExitReason_EXIT_REASON_START_FAILED:
		exit.Reason = execution.StopStartFailed
	case hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY:
		exit.Reason = execution.StopOutOfMemory
	case hostproto.ExitReason_EXIT_REASON_EXITED:
		exit.Reason = execution.StopExited
		code := int(e.GetExitCode())
		exit.ExitCode = &code
	case hostproto.ExitReason_EXIT_REASON_CRASHED, hostproto.ExitReason_EXIT_REASON_LOST, hostproto.ExitReason_EXIT_REASON_UNSPECIFIED:
		exit.Reason = execution.StopCrashed
	}
	return exit
}

func (sess *session) offerUpdate(ctx context.Context) error {
	update, err := sess.server.compute.OfferUpdate(ctx, sess.host)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	if update == nil {
		return nil
	}
	return sess.send(updateMessage(update))
}

func startFailure(err error) (string, bool) {
	var missing *secrets.NotFoundError
	var unreadable *secrets.UnreadableError
	var unconvertible *images.ConversionError
	var foreign *images.ArchitectureError
	var refused *storageRefusal
	var unrunnable *databaseSpecError
	switch {
	case err == nil:
		return "", false
	case errors.As(err, &missing):
		return missing.Error(), true
	case errors.As(err, &unreadable):
		return "secret " + unreadable.Name + " cannot be read", true
	case errors.Is(err, errImageUnpinned):
		return "the release's image has no pinned reference; deploy it again", true
	case errors.Is(err, runtimes.ErrUnknown):
		return "the release names no runtime this platform runs; deploy it again", true
	case errors.As(err, &unconvertible):
		return unconvertible.Error(), true
	case errors.As(err, &foreign):
		return foreign.Error(), true
	case errors.As(err, &refused):
		return refused.reason, true
	case errors.As(err, &unrunnable):
		return unrunnable.Error(), true
	}
	return "", false
}
