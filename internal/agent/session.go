package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	sessionQueue      = 1024
	minSessionBackoff = 250 * time.Millisecond
	maxSessionBackoff = 10 * time.Second
	stableConnection  = time.Minute
)

type sessionOut struct {
	ch     chan *hostproto.HostMessage
	cancel context.CancelFunc
}

func (a *Agent) sessions(ctx context.Context) error {
	return a.reconnect(ctx, "session", a.reconnectNow, func(ctx context.Context) error {
		err := a.runSession(ctx)
		if status.Code(err) == codes.Unauthenticated && ctx.Err() == nil {
			return errors.Join(fmt.Errorf("%w: %w", ErrCredentialRevoked, err), forgetIdentity(a.cfg.StateDir))
		}
		return err
	})
}

func (a *Agent) reconnect(ctx context.Context, what string, now <-chan struct{}, connect func(context.Context) error) error {
	retry := hostproto.NewBackoff(minSessionBackoff, maxSessionBackoff)
	for ctx.Err() == nil {
		began := time.Now()
		err := connect(ctx)
		if errors.Is(err, ErrCredentialRevoked) {
			return err
		}
		if ctx.Err() == nil {
			a.waitToReconnect(ctx, what, err, time.Since(began), now, &retry)
		}
	}
	return nil
}

func (a *Agent) waitToReconnect(ctx context.Context, what string, ended error, lasted time.Duration, now <-chan struct{}, retry *hostproto.Backoff) {
	if lasted > stableConnection {
		retry.Reset()
	}
	delay := retry.Next()
	a.log.Warn(what+" ended", "error", ended, "retry_in", delay)
	wait := time.NewTimer(delay/2 + rand.N(delay/2+1)) //nolint:gosec // jitter needs no cryptographic randomness
	defer wait.Stop()
	select {
	case <-ctx.Done():
	case <-now:
		retry.Reset()
	case <-wait.C:
	}
}

func (a *Agent) runSession(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	running, err := a.runningPlatformImages(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		a.log.Warn("listing the platform images containers run failed; the Hello names none", "error", err)
	}
	stream, err := a.control.Session(ctx)
	if err != nil {
		return fmt.Errorf("open session: %w", err)
	}
	out := &sessionOut{ch: make(chan *hostproto.HostMessage, sessionQueue), cancel: cancel}
	a.mu.Lock()
	a.session = out
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.session == out {
			a.session = nil
		}
		a.mu.Unlock()
	}()

	a.metrics.sessions.Inc()
	a.platform.forgetFailures()
	hello, exited := a.hello(running)
	if err := stream.Send(hello); err != nil {
		// A stream the server refused ends sends with io.EOF; its status
		// comes with the next receive.
		if errors.Is(err, io.EOF) {
			_, err = stream.Recv()
		}
		return fmt.Errorf("send hello: %w", err)
	}
	a.mu.Lock()
	notice, trial := a.interruption, a.trial
	a.mu.Unlock()
	if notice != nil {
		if err := stream.Send(notice.message()); err != nil {
			return fmt.Errorf("send interruption: %w", err)
		}
	}
	for _, c := range exited {
		a.goOwned(c.cleanup)
	}
	a.log.Info("session open", "containers", len(hello.GetHello().GetContainers()))
	a.pods.sessionOpened()

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	if trial != "" {
		wg.Go(func() { a.commitAfterSession(ctx) })
	}
	wg.Go(func() {
		for {
			command, err := stream.Recv()
			if err != nil {
				errs <- fmt.Errorf("receive command: %w", err)
				return
			}
			if !a.handle(command) {
				continue
			}
			ack := &hostproto.HostMessage{Body: &hostproto.HostMessage_Ack{Ack: &hostproto.Ack{CommandId: command.GetCommandId()}}}
			select {
			case out.ch <- ack:
			default:
				errs <- errors.New("session queue is full")
				return
			}
		}
	})
	wg.Go(func() {
		for {
			var m *hostproto.HostMessage
			select {
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			case m = <-out.ch:
			}
			if err := stream.Send(m); err != nil {
				errs <- fmt.Errorf("send: %w", err)
				return
			}
			if r := m.GetContainer(); r.GetPhase() == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
				if c := a.lookup(r.GetContainerId()); c != nil {
					a.goOwned(c.cleanup)
				}
			}
		}
	})
	err = <-errs
	cancel()
	wg.Wait()
	return err
}

func (a *Agent) hello(running []string) (*hostproto.HostMessage, []*container) {
	a.mu.Lock()
	defer a.mu.Unlock()
	reports := make([]*hostproto.ContainerReport, 0, len(a.containers))
	var exited []*container
	for _, c := range a.containers {
		report := c.snapshot()
		reports = append(reports, report)
		if report.GetPhase() == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
			exited = append(exited, c)
		}
	}
	return &hostproto.HostMessage{Body: &hostproto.HostMessage_Hello{Hello: &hostproto.Hello{
		BootId:                a.bootID,
		Capacity:              a.capacity,
		Containers:            reports,
		AgentVersion:          a.cfg.Version,
		Updatable:             a.updatable,
		RejectedVersion:       readMarker(a.cfg.StateDir, RejectedFile),
		SleptSeconds:          sleptSince(a.readyReserve, a.bootID, a.clock.gap()).Seconds(),
		SleepAttemptId:        a.readyReserve.ID,
		PeerAddress:           a.peerAddress,
		PodAddress:            a.pods.advertised(),
		PodCertificate:        a.pods.certificate.Certificate[0],
		DatabaseHost:          a.cfg.DatabaseHost,
		PlatformImages:        a.platform.named,
		RunningPlatformImages: running,
		Features:              a.features(),
		Abilities:             &hostproto.HostAbilities{Docker: a.dockerRefusal == "", Checkpoint: a.checkpoints},
		Processor:             string(a.processor),
	}}}, exited
}

func (a *Agent) features() []hostproto.AgentFeature {
	if !a.cfg.DatabaseHost {
		return nil
	}
	return []hostproto.AgentFeature{hostproto.AgentFeature_AGENT_FEATURE_DATABASE_IDENTITY}
}

func (a *Agent) report(m *hostproto.HostMessage) {
	a.mu.Lock()
	out := a.session
	a.mu.Unlock()
	if out == nil {
		return
	}
	select {
	case out.ch <- m:
	default:
		a.log.Warn("session queue is full; reconnecting")
		out.cancel()
	}
}

func (a *Agent) reportIfRoom(m *hostproto.HostMessage) {
	a.mu.Lock()
	out := a.session
	a.mu.Unlock()
	if out == nil || len(out.ch) > cap(out.ch)/2 {
		return
	}
	select {
	case out.ch <- m:
	default:
	}
}

func (a *Agent) handle(command *hostproto.ServerMessage) bool {
	switch body := command.GetBody().(type) {
	case *hostproto.ServerMessage_Start:
		a.start(body.Start)
	case *hostproto.ServerMessage_Stop:
		a.stop(body.Stop)
	case *hostproto.ServerMessage_Cancel:
		if c := a.lookup(body.Cancel.GetContainerId()); c != nil {
			c.cancelAttempt(body.Cancel.GetAttemptId())
		}
	case *hostproto.ServerMessage_Update:
		a.update(body.Update)
	case *hostproto.ServerMessage_PrepareReserve:
		a.prepareReserve(body.PrepareReserve)
	case *hostproto.ServerMessage_Network:
		if c := a.lookup(body.Network.GetContainerId()); c != nil {
			c.updateNetwork(body.Network.GetPolicy(), body.Network.GetVersion())
		}
	case *hostproto.ServerMessage_Workspace:
		if c := a.lookup(body.Workspace.GetContainerId()); c != nil {
			c.updateWorkspace(body.Workspace)
		}
	case *hostproto.ServerMessage_InternalNetworks:
		a.pods.update(body.InternalNetworks)
	case *hostproto.ServerMessage_Snapshot:
		a.snapshot(body.Snapshot)
	case *hostproto.ServerMessage_PublishFilesystem:
		a.publishFilesystem(body.PublishFilesystem)
	case *hostproto.ServerMessage_ResizeBlockVolume:
		a.resizeBlockVolume(command.GetCommandId(), body.ResizeBlockVolume)
		return false
	case *hostproto.ServerMessage_LayerGrants:
		a.layers.refresh(body.LayerGrants.GetLayers())
	case *hostproto.ServerMessage_PlatformImages:
		for _, image := range body.PlatformImages.GetImages() {
			a.layers.refresh(image.GetLayers())
		}
		a.platform.update(body.PlatformImages.GetImages())
	case *hostproto.ServerMessage_StorageGrant:
		workspace := body.StorageGrant.GetWorkspaceId()
		if a.cfg.DatabaseHost {
			a.log.Error("refusing a storage grant: a database host holds no workspace's storage credentials", "workspace_id", workspace)
			return false
		}
		if err := a.volumes.grant(body.StorageGrant); err != nil {
			a.log.Error("storing a storage grant failed", "workspace_id", workspace, "error", err)
			return false
		}
		a.goOwned(func(ctx context.Context) {
			if err := a.volumes.refreshGrant(ctx, workspace); err != nil {
				a.log.Error("handing a storage grant to the snapshotter failed", "workspace_id", workspace, "error", err)
				return
			}
			a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_Ack{Ack: &hostproto.Ack{CommandId: command.GetCommandId()}}})
		})
		return false
	default:
		a.log.Warn("ignoring unknown command", "command_id", command.GetCommandId())
	}
	return true
}

func (a *Agent) start(spec *hostproto.StartContainer) {
	id := spec.GetContainerId()
	if _, err := uuid.Parse(id); err != nil {
		a.log.Warn("ignoring start with an invalid container id", "container_id", id)
		return
	}
	if spec.GetBuild() != nil {
		a.startBuild(spec)
		return
	}
	a.mu.Lock()
	c, known := a.containers[id]
	if !known {
		c = a.newContainer(id, spec.GetFunction().GetHandler(), int(spec.GetFunction().GetSlots()), spec.GetHttp(), hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING)
		c.runtime = runtimeOf(spec)
		c.docker = spec.GetDocker()
		c.checkpointable = spec.GetCheckpointable()
		c.changes = spec.GetChanges().GetSha256()
		c.stopGrace = time.Duration(spec.GetPod().GetStopGraceSeconds()) * time.Second
		a.containers[id] = c
	}
	a.mu.Unlock()
	c.report()
	if !known {
		a.goOwned(func(ctx context.Context) { c.launch(ctx, spec) })
		return
	}
	a.layers.refresh(spec.GetLayers())
}

func (a *Agent) stop(stop *hostproto.StopContainer) {
	id := stop.GetContainerId()
	if _, err := uuid.Parse(id); err != nil {
		a.log.Warn("ignoring stop with an invalid container id", "container_id", id)
		return
	}
	a.mu.Lock()
	c, known := a.containers[id]
	if !known {
		c = a.newContainer(id, "", 0, nil, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
		c.exit = &hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_STOPPED, Message: "the container is not running on its machine"}
		c.exitedAt = time.Now()
		a.containers[id] = c
	}
	a.mu.Unlock()
	if !known {
		c.report()
		return
	}
	c.stop(time.Duration(stop.GetGraceSeconds()) * time.Second)
}
