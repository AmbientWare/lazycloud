package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	// PodConnectTimeout bounds how long a connection waits for a cold pod.
	PodConnectTimeout = 175 * time.Second
	leaseRenewal      = 10 * time.Second
)

var (
	errPortNotExposed = errors.New("the port is not exposed")
	errPodNotReady    = errors.New("no container of the pod became ready in time")
	errPodStartFailed = errors.New("the pod failed to start")
)

// podRefusedError is a pod that takes no connections, as what an HTTP
// caller is told: it is stopped, or its app is paused.
type podRefusedError string

func (e podRefusedError) Error() string { return string(e) }

const errPodStopped podRefusedError = "the pod is stopped"

func podRefused(err error) bool {
	_, refused := errors.AsType[podRefusedError](err)
	return refused
}

func portLabel(label string) (uuid.UUID, int, bool) {
	stem, digits, ok := cutLast(label, "-")
	if !ok || digits == "" || digits[0] == '0' {
		return uuid.Nil, 0, false
	}
	port, err := strconv.Atoi(digits)
	if err != nil || port < 1 || port > 65535 {
		return uuid.Nil, 0, false
	}
	id, err := uuid.Parse(stem)
	if err != nil {
		return uuid.Nil, 0, false
	}
	return id, port, true
}

// Pod is the address of a pod or sandbox port on the edge.
func (u URLs) Pod(id uuid.UUID, port string) string {
	return u.build(u.host(id.String()+"-"+port), "")
}

// PodURL is where a pod release answers: its one port, or <PORT> to fill
// in when it has several. Empty without ports.
func (e *Edge) PodURL(release uuid.UUID, spec apitypes.WorkloadSpec) string {
	ports := execution.PodPorts(spec)
	switch len(ports) {
	case 0:
		return ""
	case 1:
		if spec.Pod != nil && spec.Pod.Tcp != nil && *spec.Pod.Tcp {
			return e.tcpURL(release, ports[0])
		}
		return e.urls.Pod(release, strconv.Itoa(ports[0]))
	}
	return e.urls.Pod(release, "<PORT>")
}

// ContainerPortURL is where a container's port answers.
func (e *Edge) ContainerPortURL(container uuid.UUID, port int) string {
	return e.urls.Pod(container, strconv.Itoa(port))
}

type podTarget struct {
	workspace     identity.WorkspaceID
	workspaceName string
	app           string
	appID         uuid.UUID
	workload      uuid.UUID
	release       *uuid.UUID
	container     *uuid.UUID
	port          int
	spec          apitypes.WorkloadSpec
	// refusal is why the pod takes no connections; nil while it does.
	refusal error
}

func (t podTarget) exposing(ports []int) (podTarget, error) {
	if !slices.Contains(ports, t.port) {
		return podTarget{}, errPortNotExposed
	}
	return t, nil
}

func (t podTarget) authorized() bool { return t.spec.Authorized != nil && *t.spec.Authorized }

func (e *Edge) resolvePod(ctx context.Context, id uuid.UUID, port int) (podTarget, error) {
	route, err := e.execution.Route(ctx, execution.ContainerID(id))
	switch {
	case err == nil:
		if route.Kind != apitypes.WorkloadKindPod && route.Kind != apitypes.WorkloadKindSandbox {
			return podTarget{}, errNoRoute
		}
		return podTarget{
			workspace: route.Workspace, workspaceName: route.WorkspaceName, app: route.App, appID: route.AppID, workload: route.Workload,
			container: &id, port: port, spec: route.Spec,
		}.exposing(route.Ports)
	case !errors.Is(err, execution.ErrNotFound):
		return podTarget{}, err
	}
	release, err := e.execution.PodRelease(ctx, id)
	if errors.Is(err, execution.ErrNotFound) {
		return podTarget{}, errNoRoute
	}
	if err != nil {
		return podTarget{}, err
	}
	if release.Kind != apitypes.WorkloadKindPod {
		return podTarget{}, errNoRoute
	}
	return podTarget{
		workspace: release.Workspace, workspaceName: release.WorkspaceName, app: release.App, appID: release.AppID, workload: release.Workload,
		release: &id, port: port, spec: release.Spec, refusal: release.Refusal,
	}.exposing(execution.PodPorts(release.Spec))
}

func (e *Edge) podContainer(ctx context.Context, t podTarget, deadline time.Time) (execution.ContainerID, uuid.UUID, error) {
	ctx, span := telemetry.Start(ctx, "edge.pod_container", trace.WithAttributes(attribute.String("lazycloud.workload_id", t.workload.String())))
	c, woken, err := e.pickPodContainer(ctx, t, deadline)
	span.SetAttributes(attribute.Bool("lazycloud.cold", woken))
	if err == nil {
		span.SetAttributes(telemetry.Container(uuid.UUID(c.Container).String()))
		if woken {
			span.AddLink(trace.Link{SpanContext: telemetry.SpanContextOf(c.Traceparent)})
		}
	}
	telemetry.Fail(span, err)
	return c.Container, c.Host, err
}

func (e *Edge) pickPodContainer(ctx context.Context, t podTarget, deadline time.Time) (execution.ReadyContainer, bool, error) {
	for t.container != nil {
		wake := e.podWaits.subscribe(t.workload)
		route, err := e.execution.Route(ctx, execution.ContainerID(*t.container))
		if err != nil {
			return execution.ReadyContainer{}, false, err
		}
		switch {
		case route.State == execution.ContainerReady && route.Host != nil:
			return execution.ReadyContainer{Container: route.ID, Host: *route.Host}, false, nil
		case route.State == execution.ContainerDraining || route.State == execution.ContainerStopped:
			return execution.ReadyContainer{}, false, errPodStopped
		}
		if err := awaitPod(ctx, wake, deadline); err != nil {
			return execution.ReadyContainer{}, false, err
		}
	}
	if t.refusal != nil {
		return execution.ReadyContainer{}, false, podRefusedError(t.refusal.Error())
	}
	woken := false
	var wokeAt time.Time
	for {
		wake := e.podWaits.subscribe(t.workload)
		ready, err := e.execution.ReadyContainers(ctx, t.workload)
		if err != nil {
			return execution.ReadyContainer{}, woken, err
		}
		pick := -1
		for n, c := range ready {
			if c.Release == *t.release {
				pick = n
				break
			}
		}
		if pick < 0 && len(ready) > 0 {
			pick = 0
		}
		if pick >= 0 {
			return ready[pick], woken, nil
		}
		if woken {
			reason, err := e.execution.PodStartFailure(ctx, t.workload, wokeAt)
			if err != nil {
				return execution.ReadyContainer{}, woken, err
			}
			if reason != "" {
				return execution.ReadyContainer{}, woken, fmt.Errorf("%w: %s", errPodStartFailed, reason)
			}
		}
		if !woken {
			wokeAt = time.Now().Add(-time.Second)
			held, err := e.execution.WakePod(ctx, t.workspace, t.workload)
			if err != nil {
				if apitypes.CodeOf(err) == apitypes.Conflict {
					return execution.ReadyContainer{}, woken, podRefusedError(err.Error())
				}
				return execution.ReadyContainer{}, woken, err
			}
			if held != nil {
				return execution.ReadyContainer{}, woken, fmt.Errorf("%w: %s", errPodStartFailed, held.Message)
			}
			woken = true
		}
		if err := awaitPod(ctx, wake, deadline); err != nil {
			return execution.ReadyContainer{}, woken, err
		}
	}
}

// awaitPod waits for a change to the pod's containers, or a second when no
// notification announces one, and fails once deadline has passed.
func awaitPod(ctx context.Context, wake <-chan struct{}, deadline time.Time) error {
	timer := time.NewTimer(min(time.Until(deadline), time.Second))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for the pod: %w", ctx.Err())
	case <-wake:
	case <-timer.C:
	}
	if time.Now().After(deadline) {
		return errPodNotReady
	}
	return nil
}

// ConnectPod resolves, authorizes nothing, picks and holds a pod container
// for a connection the caller has authorized: the server's SSH tunnel.
// release ends the hold.
func (e *Edge) ConnectPod(ctx context.Context, workspace identity.WorkspaceID, workload uuid.UUID) (execution.ContainerID, uuid.UUID, func(), error) {
	t := podTarget{workspace: workspace, workload: workload, release: &uuid.Nil}
	container, host, err := e.podContainer(ctx, t, time.Now().Add(PodConnectTimeout))
	if err != nil {
		return execution.ContainerID{}, uuid.Nil, nil, err
	}
	return container, host, e.holds.hold(uuid.UUID(container)), nil
}

func (e *Edge) servePod(w http.ResponseWriter, r *http.Request, id uuid.UUID, port int) {
	ctx := r.Context()
	t, err := e.resolvePod(ctx, id, port)
	if err != nil {
		e.failPod(w, r, err)
		return
	}
	platformTokenConsumed := t.authorized()
	if platformTokenConsumed && e.turnedAway(w, r, &workload{workspace: t.workspace, workspaceName: t.workspaceName, app: t.app}) {
		return
	}
	flow := e.OpenFlow(t.workspace, t.appID, t.workload)
	defer flow.Close()
	w = flow.meter(w)
	container, host, err := e.podContainer(ctx, t, time.Now().Add(PodConnectTimeout))
	if err != nil {
		e.failPod(w, r, err)
		return
	}
	defer e.holds.hold(uuid.UUID(container))()
	out := r.Clone(ctx)
	upgrade := r.Header.Get("Upgrade") != ""
	header := e.requestHead(r, platformTokenConsumed, upgrade, &requestBody{stream: r.Body}, uuid.New())
	out.Header = http.Header{}
	hostproto.HeadersIn(out.Header, header.GetHeaders())
	out.Header.Del(RequestIDHeader)
	if upgrade {
		out.Body = http.NoBody
	}
	resp, err := e.RoundTrip(ctx, host, uuid.UUID(container), Target{Port: port}, out)
	if err != nil {
		e.failPod(w, r, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		tunnel, ok := resp.Body.(io.ReadWriteCloser)
		if !ok {
			writeError(w, http.StatusBadGateway, "the upgrade did not open a tunnel")
			return
		}
		switchProtocols(w, resp.Header, tunnel)
		return
	}
	for name, values := range resp.Header {
		if hostproto.IsHopHeader(name) {
			continue
		}
		for _, v := range values {
			w.Header().Add(name, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, bodyChunk)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
}

func switchProtocols(w http.ResponseWriter, header http.Header, tunnel io.ReadWriteCloser) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the connection cannot be upgraded")
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	_ = header.Write(rw)
	_, _ = rw.WriteString("\r\n")
	if err := rw.Flush(); err != nil {
		return
	}
	pipe(conn, rw.Reader, tunnel, endedTunnelQuiet)
}

// endedTunnelQuiet is how long a tunnel whose caller has ended what it sends
// stays open while the container sends nothing. A caller that has gone looks
// the same as one that still reads the reply, until a write to it fails.
const endedTunnelQuiet = 5 * time.Minute

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func pipe(conn net.Conn, in io.Reader, tunnel io.ReadWriteCloser, quiet time.Duration) {
	var ended atomic.Bool
	silent := time.AfterFunc(math.MaxInt64, func() { _ = tunnel.Close() })
	defer silent.Stop()
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(tunnel, in)
		if cw, ok := tunnel.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		ended.Store(true)
		silent.Reset(quiet)
	})
	_, _ = io.Copy(writerFunc(func(p []byte) (int, error) {
		if ended.Load() {
			silent.Reset(quiet)
		}
		return conn.Write(p)
	}), tunnel)
	_ = conn.Close()
	_ = tunnel.Close()
	wg.Wait()
}

func (e *Edge) failPod(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errPortNotExposed), podRefused(err):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errPodNotReady), errors.Is(err, ErrContainerUnreachable), errors.Is(err, errPodStartFailed):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		e.fail(w, r, err)
	}
}

type podWaits struct {
	mu      sync.Mutex
	waiting map[uuid.UUID]chan struct{}
}

func (p *podWaits) subscribe(workload uuid.UUID) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waiting == nil {
		p.waiting = map[uuid.UUID]chan struct{}{}
	}
	ch, ok := p.waiting[workload]
	if !ok {
		ch = make(chan struct{})
		p.waiting[workload] = ch
	}
	return ch
}

func (p *podWaits) wake(workload uuid.UUID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ch, ok := p.waiting[workload]; ok {
		close(ch)
		delete(p.waiting, workload)
	}
}

type containerHolds struct {
	mu     sync.Mutex
	counts map[uuid.UUID]int
	ended  map[uuid.UUID]bool
	first  chan struct{}
}

func (h *containerHolds) hold(container uuid.UUID) func() {
	h.mu.Lock()
	if h.counts == nil {
		h.counts, h.ended = map[uuid.UUID]int{}, map[uuid.UUID]bool{}
	}
	h.counts[container]++
	fresh := h.counts[container] == 1
	delete(h.ended, container)
	h.mu.Unlock()
	if fresh {
		select {
		case h.first <- struct{}{}:
		default:
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.counts[container]--; h.counts[container] <= 0 {
				delete(h.counts, container)
				h.ended[container] = true
			}
		})
	}
}

func (h *containerHolds) take() (held, ended []execution.ContainerID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.counts {
		held = append(held, execution.ContainerID(id))
	}
	for id := range h.ended {
		ended = append(ended, execution.ContainerID(id))
	}
	clear(h.ended)
	return held, ended
}

func (e *Edge) renewHolds(ctx context.Context) {
	ticker := time.NewTicker(leaseRenewal)
	defer ticker.Stop()
	for {
		held, ended := e.holds.take()
		if err := e.execution.HoldContainers(ctx, e.id, held); err != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "renewing container leases failed", "error", err)
		}
		if err := e.execution.ReleaseContainers(ctx, e.id, ended); err != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "ending container leases failed", "error", err)
		}
		select {
		case <-ctx.Done():
			held, ended := e.holds.take()
			_ = e.execution.ReleaseContainers(context.WithoutCancel(ctx), e.id, append(held, ended...))
			return
		case <-ticker.C:
		case <-e.holds.first:
		}
	}
}
