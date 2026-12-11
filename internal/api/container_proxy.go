package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

var errContainerNotRunning error = &apitypes.Error{Code: apitypes.Unavailable, Message: "the container is not running"}

// notReady answers a call that needs a ready container. Unavailable invites
// a retry, so only a container that can still become ready answers it.
func notReady(state execution.ContainerState) error {
	switch state {
	case execution.ContainerStopped, execution.ContainerDraining:
		return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("the container is %s", state)}
	case execution.ContainerPending, execution.ContainerStarting:
		return errStillStarting
	case execution.ContainerReady:
	}
	return errContainerNotRunning
}

const (
	shellReadyWait   = 5 * time.Minute
	maxSocketMessage = 1<<20 + 64
	holdRenewal      = 10 * time.Second
)

type requestKey struct{}

func withRequest(f StrictHandlerFunc, _ string) StrictHandlerFunc {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		return f(context.WithValue(ctx, requestKey{}, r), w, r, request)
	}
}

func requestFrom(ctx context.Context) *http.Request {
	r, _ := ctx.Value(requestKey{}).(*http.Request)
	return r
}

func (s *server) userContainer(ctx context.Context, container execution.ContainerID) (execution.ContainerRoute, error) {
	route, err := s.owners.Execution.RouteFor(ctx, execution.CallerUser, workspaceFrom(ctx).ID, container)
	if err != nil {
		return execution.ContainerRoute{}, err
	}
	return route, ownsInstance(ctx, route.CreatedBy)
}

func (s *server) liveContainer(ctx context.Context, container uuid.UUID) (execution.ContainerRoute, error) {
	route, err := s.userContainer(ctx, execution.ContainerID(container))
	if err != nil {
		return execution.ContainerRoute{}, err
	}
	if route.State != execution.ContainerReady || route.Host == nil {
		return execution.ContainerRoute{}, notReady(route.State)
	}
	return route, s.owners.Execution.Touch(ctx, route.ID)
}

func (s *server) forward(ctx context.Context, container uuid.UUID, body any) (written, error) {
	route, err := s.liveContainer(ctx, container)
	if err != nil {
		return nil, err
	}
	r := requestFrom(ctx)
	_, suffix, ok := strings.Cut(r.URL.Path, "/containers/"+container.String())
	if !ok {
		return nil, fmt.Errorf("%w: unexpected path %s", errInvalidRequest, r.URL.Path)
	}
	target := "http://container" + suffix
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var reader io.Reader = http.NoBody
	length := int64(0)
	switch b := body.(type) {
	case nil:
	case io.Reader:
		reader, length = b, r.ContentLength
	default:
		encoded, err := json.Marshal(b)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		reader, length = bytes.NewReader(encoded), int64(len(encoded))
	}
	out, err := http.NewRequestWithContext(ctx, r.Method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("build control request: %w", err)
	}
	out.ContentLength = length
	if ct := r.Header.Get("Content-Type"); ct != "" {
		out.Header.Set("Content-Type", ct)
	}
	if body != nil {
		if _, ok := body.(io.Reader); !ok {
			out.Header.Set("Content-Type", "application/json")
		}
	}
	resp, err := s.owners.Edge.RoundTrip(ctx, *route.Host, container, edge.ControlAPI, out) //nolint:bodyclose // The response closes it.
	if err != nil {
		return nil, err
	}
	return func(w http.ResponseWriter) error {
		defer func() { _ = resp.Body.Close() }()
		// What a container is sent stays on the platform, as when a pod
		// reaches a pod.
		if _, inside := containerFrom(ctx); !inside {
			flow := s.owners.Edge.OpenFlow(route.Workspace, route.AppID, route.Workload)
			defer flow.Close()
			w = flow.Writer(w)
		}
		for _, name := range []string{"Content-Type", "Content-Length", "Lazycloud-Truncated", "Content-Disposition"} {
			if v := resp.Header.Get(name); v != "" {
				w.Header().Set(name, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if _, err := io.Copy(w, resp.Body); err != nil && ctx.Err() == nil {
			// The status is sent; dropping the connection tells the client
			// the body is incomplete.
			panic(http.ErrAbortHandler)
		}
		return nil
	}, nil
}

func (s *server) ListProcesses(ctx context.Context, req ListProcessesRequestObject) (ListProcessesResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) StartProcess(ctx context.Context, req StartProcessRequestObject) (StartProcessResponseObject, error) {
	return s.forward(ctx, req.Container, req.Body)
}

func (s *server) GetProcess(ctx context.Context, req GetProcessRequestObject) (GetProcessResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) KillProcess(ctx context.Context, req KillProcessRequestObject) (KillProcessResponseObject, error) {
	body := req.Body
	if body == nil {
		body = &apitypes.KillRequest{}
	}
	return s.forward(ctx, req.Container, body)
}

func (s *server) ListContainerFiles(ctx context.Context, req ListContainerFilesRequestObject) (ListContainerFilesResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) DeleteContainerFile(ctx context.Context, req DeleteContainerFileRequestObject) (DeleteContainerFileResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) StatContainerFile(ctx context.Context, req StatContainerFileRequestObject) (StatContainerFileResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) DownloadContainerFile(ctx context.Context, req DownloadContainerFileRequestObject) (DownloadContainerFileResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) UploadContainerFile(ctx context.Context, req UploadContainerFileRequestObject) (UploadContainerFileResponseObject, error) {
	return s.forward(ctx, req.Container, req.Body)
}

func (s *server) FindInContainerFiles(ctx context.Context, req FindInContainerFilesRequestObject) (FindInContainerFilesResponseObject, error) {
	return s.forward(ctx, req.Container, req.Body)
}

func (s *server) ReplaceInContainerFiles(ctx context.Context, req ReplaceInContainerFilesRequestObject) (ReplaceInContainerFilesResponseObject, error) {
	return s.forward(ctx, req.Container, req.Body)
}

func (s *server) CreateContainerDirectory(ctx context.Context, req CreateContainerDirectoryRequestObject) (CreateContainerDirectoryResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) DeleteContainerDirectory(ctx context.Context, req DeleteContainerDirectoryRequestObject) (DeleteContainerDirectoryResponseObject, error) {
	return s.forward(ctx, req.Container, nil)
}

func (s *server) StreamContainerOutput(ctx context.Context, req StreamContainerOutputRequestObject) (StreamContainerOutputResponseObject, error) {
	ws := workspaceFrom(ctx)
	if _, err := s.userContainer(ctx, execution.ContainerID(req.Container)); err != nil {
		return nil, err
	}
	query := execution.LogQuery{
		After: pick.Value(req.Params.After), Tail: pick.Value(req.Params.Tail), Follow: pick.Value(req.Params.Follow), Heartbeat: logHeartbeat,
	}
	return ndjson(s, ctx, containerLogOut, func(emit func([]execution.ContainerLogEntry) error) error {
		return s.owners.Execution.StreamContainerOutput(ctx, s.owners.Listener, execution.CallerUser, ws.ID, execution.ContainerID(req.Container), query, emit)
	}, "container output stream", "container", req.Container.String()), nil
}

func containerLogOut(e execution.ContainerLogEntry) apitypes.ContainerLogEntry {
	return apitypes.ContainerLogEntry{Id: e.ID, Stream: apitypes.ContainerLogEntryStream(e.Stream), Data: e.Data, Time: e.Time}
}

// Browsers send the session cookie on cross-site WebSocket upgrades, which
// are GETs that authenticate does not origin-check.
func (s *server) acceptSocket(ctx context.Context, w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	if p, ok := principalFrom(ctx); ok && p.Session != nil && s.refuseCrossOrigin(w, r) {
		return nil, errors.New("cross-origin socket refused")
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil, fmt.Errorf("accept websocket: %w", err)
	}
	conn.SetReadLimit(maxSocketMessage)
	return conn, nil
}

func (s *server) holdWhile(ctx context.Context, container execution.ContainerID) func() {
	holder := uuid.New()
	ids := []execution.ContainerID{container}
	_ = s.owners.Execution.HoldContainers(ctx, holder, ids)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(holdRenewal)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				_ = s.owners.Execution.HoldContainers(ctx, holder, ids)
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
		_ = s.owners.Execution.ReleaseContainers(context.WithoutCancel(ctx), holder, ids)
	}
}

func (s *server) OpenContainerShell(ctx context.Context, req OpenContainerShellRequestObject) (OpenContainerShellResponseObject, error) {
	if _, err := s.userContainer(ctx, execution.ContainerID(req.Container)); err != nil {
		return nil, err
	}
	return shellSocket{ctx: ctx, server: s, container: execution.ContainerID(req.Container)}, nil
}

type shellSocket struct {
	ctx       context.Context // Lives for one response.
	server    *server
	container execution.ContainerID
}

func (sh shellSocket) VisitOpenContainerShellResponse(w http.ResponseWriter) error {
	ctx, s := sh.ctx, sh.server
	client, err := s.acceptSocket(ctx, w, requestFrom(ctx))
	if err != nil {
		return nil
	}
	defer func() { _ = client.CloseNow() }()
	route, err := s.waitReady(ctx, sh.container)
	if err != nil {
		sendSocketError(ctx, client, err.Error())
		// Try again later invites a retry, as unavailable does.
		status := websocket.StatusTryAgainLater
		if code := apitypes.CodeOf(err); code != apitypes.Unavailable && code != apitypes.Internal {
			status = websocket.StatusPolicyViolation
		}
		_ = client.Close(status, database.Truncate(err.Error(), 120))
		return nil
	}
	defer s.holdWhile(ctx, sh.container)()
	query := requestFrom(ctx).URL.RawQuery
	httpClient := &http.Client{Transport: containerTransport{edge: s.owners.Edge, host: *route.Host, container: uuid.UUID(sh.container)}}
	upstream, resp, err := websocket.Dial(ctx, "ws://container/shell?"+query, &websocket.DialOptions{HTTPClient: httpClient, CompressionMode: websocket.CompressionDisabled})
	if resp != nil && resp.Body != nil && err != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		sendSocketError(ctx, client, "the shell could not start: "+err.Error())
		_ = client.Close(websocket.StatusInternalError, "the shell could not start")
		return nil
	}
	defer func() { _ = upstream.CloseNow() }()
	upstream.SetReadLimit(maxSocketMessage)
	flow := s.owners.Edge.OpenFlow(route.Workspace, route.AppID, route.Workload)
	defer flow.Close()
	relaySockets(ctx, client, upstream, flow)
	return nil
}

const containerWaitBackstop = 2 * time.Second

func (s *server) waitReady(ctx context.Context, container execution.ContainerID) (execution.ContainerRoute, error) {
	deadline := time.Now().Add(shellReadyWait)
	wake, cancel := s.owners.Listener.Subscribe(database.ChannelContainerOp, container.String())
	defer cancel()
	for {
		route, err := s.owners.Execution.Route(ctx, container)
		if err != nil {
			return route, err
		}
		switch route.State {
		case execution.ContainerReady:
			if route.Host != nil {
				return route, nil
			}
		case execution.ContainerStopped, execution.ContainerDraining:
			return route, notReady(route.State)
		case execution.ContainerPending, execution.ContainerStarting:
		}
		if time.Now().After(deadline) {
			return route, errContainerNotRunning
		}
		select {
		case <-ctx.Done():
			return route, fmt.Errorf("wait for the container: %w", ctx.Err())
		case <-wake:
		case <-time.After(containerWaitBackstop):
		}
	}
}

func relaySockets(ctx context.Context, client, upstream *websocket.Conn, flow *edge.Flow) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	copyMessages := func(from, to *websocket.Conn, sent func(int)) {
		defer cancel()
		for {
			kind, data, err := from.Read(ctx)
			if err != nil {
				status := websocket.CloseStatus(err)
				if status == -1 {
					status = websocket.StatusNormalClosure
				}
				_ = to.Close(status, "")
				return
			}
			if err := to.Write(ctx, kind, data); err != nil {
				return
			}
			sent(len(data))
		}
	}
	done := make(chan struct{})
	go func() { // waited for below
		defer close(done)
		copyMessages(upstream, client, flow.Sent)
	}()
	copyMessages(client, upstream, func(int) {})
	<-done
}

func sendSocketError(ctx context.Context, conn *websocket.Conn, message string) {
	data, _ := json.Marshal(map[string]string{"type": "error", "message": message}) // A string map encodes.
	_ = conn.Write(ctx, websocket.MessageText, data)
}

type containerTransport struct {
	edge      *edge.Edge
	host      uuid.UUID
	container uuid.UUID
}

func (t containerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.edge.RoundTrip(r.Context(), t.host, t.container, edge.ControlAPI, r)
}

func (s *server) OpenSshTunnel(ctx context.Context, req OpenSshTunnelRequestObject) (OpenSshTunnelResponseObject, error) {
	ws := workspaceFrom(ctx)
	return sshTunnel{ctx: ctx, server: s, workspace: ws.ID, app: req.App, pod: req.Name}, nil
}

type sshTunnel struct {
	ctx       context.Context // Lives for one response.
	server    *server
	workspace identity.WorkspaceID
	app, pod  string
}

func (t sshTunnel) VisitOpenSshTunnelResponse(w http.ResponseWriter) error {
	ctx, s := t.ctx, t.server
	// The socket opens before the pod is ready, so a proxy in front of the
	// server does not time the handshake out while a pod wakes.
	client, err := s.acceptSocket(ctx, w, requestFrom(ctx))
	if err != nil {
		return nil
	}
	defer func() { _ = client.CloseNow() }()
	pod, err := s.owners.Execution.PodForSSH(ctx, t.workspace, t.app, t.pod)
	if err != nil {
		reason := err.Error()
		if errors.Is(err, execution.ErrNotFound) {
			reason = fmt.Sprintf("pod %s/%s not found", t.app, t.pod)
		}
		_ = client.Close(websocket.StatusPolicyViolation, database.Truncate(reason, 120))
		return nil
	}
	container, host, release, err := s.owners.Edge.ConnectPod(ctx, t.workspace, pod.Workload)
	if err != nil {
		_ = client.Close(websocket.StatusTryAgainLater, database.Truncate(err.Error(), 120))
		return nil
	}
	defer release()
	out, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://container/ssh", http.NoBody)
	if err != nil {
		return nil
	}
	out.Header.Set("Connection", "Upgrade")
	out.Header.Set("Upgrade", edge.TunnelProtocol)
	resp, err := s.owners.Edge.RoundTrip(ctx, host, uuid.UUID(container), edge.ControlAPI, out)
	if err != nil {
		_ = client.Close(websocket.StatusTryAgainLater, database.Truncate(err.Error(), 120))
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	tunnel, ok := resp.Body.(io.ReadWriter)
	if resp.StatusCode != http.StatusSwitchingProtocols || !ok {
		_ = client.Close(websocket.StatusInternalError, "the pod's SSH server refused the connection ("+strconv.Itoa(resp.StatusCode)+")")
		return nil
	}
	flow := s.owners.Edge.OpenFlow(t.workspace, pod.App, pod.Workload)
	defer flow.Close()
	bridgeTunnel(ctx, client, tunnel, flow)
	return nil
}

func bridgeTunnel(ctx context.Context, client *websocket.Conn, tunnel io.ReadWriter, flow *edge.Flow) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { // waited for below
		defer close(done)
		defer cancel()
		buf := make([]byte, 64<<10)
		for {
			n, err := tunnel.Read(buf)
			if n > 0 {
				if werr := client.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					return
				}
				flow.Sent(n)
			}
			if err != nil {
				_ = client.Close(websocket.StatusNormalClosure, "")
				return
			}
		}
	}()
	for {
		_, data, err := client.Read(ctx)
		if err != nil {
			break
		}
		if _, err := tunnel.Write(data); err != nil {
			break
		}
	}
	if cw, ok := tunnel.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	cancel()
	<-done
}
