package agent

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func forwardingAgent(t *testing.T, serving *hostproto.HttpServing, logs io.Writer) (*dataServer, *container) {
	t.Helper()
	server := newHostServer()
	a, conn := newTestAgent(t, server, logs)
	phase := hostproto.ContainerPhase_CONTAINER_PHASE_READY
	if serving != nil {
		phase = hostproto.ContainerPhase_CONTAINER_PHASE_STARTING
	}
	c := a.newContainer(uuid.NewString(), "", 1, serving, phase)
	c.started = true
	a.containers[c.id] = c
	data := &dataLink{a: a, client: hostproto.NewHostDataClient(conn)}
	a.goOwned(data.run)
	l, err := c.listenLink(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c.link = l
	l.serve()
	t.Cleanup(func() { l.close(0) })
	return server.data, c
}

func supervisorReady(t *testing.T, c *container, admits bool) {
	t.Helper()
	stream, err := linkClient(t, c.link.path).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Ready{Ready: &hostproto.SlotsReady{Admits: admits}}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the container serves once its supervisor said it is ready", func() bool {
		serves, _ := c.servesHTTP()
		return serves
	})
}

func serveSocket(t *testing.T, c *container, socket string, handler http.Handler) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(c.linkDir(), socket))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func tunnelTo(t *testing.T, w http.ResponseWriter, r *http.Request, address string) {
	t.Helper()
	upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", address)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + supervisor.TunnelProtocol + "\r\n\r\n")
	_ = buffered.Flush()
	go func() {
		_, _ = io.Copy(upstream, buffered)
		_ = upstream.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(conn, upstream)
	_ = conn.Close()
	_ = upstream.Close()
}

func TestControlAndPortRequestsReachTheSupervisorSocket(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, nil, os.Stderr)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "echo" {
			conn, buffered, _ := http.NewResponseController(w).Hijack()
			_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
			_ = buffered.Flush()
			line, _ := buffered.ReadString('\n')
			_, _ = conn.Write([]byte("echo " + line))
			_ = conn.Close()
			return
		}
		_, _ = fmt.Fprintf(w, "port saw %s %s for %s", r.Method, r.URL.RequestURI(), r.Host)
	}))
	t.Cleanup(app.Close)
	_, appPort, _ := net.SplitHostPort(app.Listener.Addr().String())
	serveSocket(t, c, controlSocketName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/ports/"+appPort && r.Header.Get("Upgrade") == supervisor.TunnelProtocol:
			tunnelTo(t, w, r, app.Listener.Addr().String())
		case strings.HasPrefix(r.URL.Path, "/ports/"):
			http.Error(w, `{"code":"unavailable","message":"connection refused"}`, http.StatusBadGateway)
		default:
			body, _ := io.ReadAll(r.Body)
			_, _ = fmt.Fprintf(w, "control saw %s %s %s", r.Method, r.URL.RequestURI(), body)
		}
	}))

	got := data.forward(t, controlHead(c.id, http.MethodPost, "/files/find?path=/workspace"), `{"pattern":"x"}`)
	if got.status != http.StatusOK || got.body != `control saw POST /files/find?path=/workspace {"pattern":"x"}` {
		t.Fatalf("control request: %+v", got)
	}
	port, _ := strconvAtoi32(appPort)
	got = data.forward(t, portHead(c.id, port, "/index.html?q=1"), "")
	if got.status != http.StatusOK || got.body != "port saw GET /index.html?q=1 for pod.example" {
		t.Fatalf("port request: %+v", got)
	}

	call := data.tunnel(t, portHead(c.id, port, "/ws",
		&hostproto.Header{Name: "Connection", Value: "Upgrade"}, &hostproto.Header{Name: "Upgrade", Value: "echo"}))
	if err := call.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: []byte("hello\n")}}); err != nil {
		t.Fatal(err)
	}
	var echoed strings.Builder
	for !strings.HasSuffix(echoed.String(), "\n") {
		m, err := call.stream.Recv()
		if err != nil {
			t.Fatalf("tunnel: %v after %q", err, echoed.String())
		}
		echoed.Write(m.GetData())
	}
	if echoed.String() != "echo hello\n" {
		t.Fatalf("tunnel echoed %q", echoed.String())
	}

	refused := data.forward(t, portHead(c.id, 1, "/", nil...), "")
	if refused.err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING || !strings.Contains(refused.err.GetMessage(), "connection refused") {
		t.Fatalf("refused port: %+v", refused)
	}
	unknown := data.forward(t, controlHead(uuid.NewString(), http.MethodGet, "/processes"), "")
	if unknown.err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING {
		t.Fatalf("unknown container: %+v", unknown)
	}
	c.mu.Lock()
	c.started = false
	c.mu.Unlock()
	unstarted := data.forward(t, portHead(c.id, port, "/"), "")
	if unstarted.err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING {
		t.Fatalf("unstarted container: %+v", unstarted)
	}
}

func TestATunnelsCallerReadsTheReplyAfterItEndsWhatItSends(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, nil, os.Stderr)
	app := testkit.Listen(t)
	go func() {
		conn, err := app.Accept()
		if err != nil {
			return
		}
		asked, _ := io.ReadAll(conn)
		_, _ = conn.Write(append([]byte("answer to "), asked...))
		_ = conn.Close()
	}()
	serveSocket(t, c, controlSocketName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnelTo(t, w, r, app.Addr().String())
	}))
	head := controlHead(c.id, http.MethodGet, "/ports/8000")
	head.GetControl().Headers = []*hostproto.Header{{Name: "Connection", Value: "Upgrade"}, {Name: "Upgrade", Value: supervisor.TunnelProtocol}}
	call := data.tunnel(t, head)
	for _, m := range []*hostproto.ForwardDown{
		{Body: &hostproto.ForwardDown_Data{Data: []byte("the question")}},
		{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}},
	} {
		if err := call.stream.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	var reply strings.Builder
	for {
		m, err := call.stream.Recv()
		if err != nil {
			t.Fatalf("the tunnel ended with %v after the reply %q", err, reply.String())
		}
		if m.GetEnd() != nil {
			break
		}
		reply.Write(m.GetData())
	}
	if reply.String() != "answer to the question" {
		t.Fatalf("a caller that ended what it sent read %q", reply.String())
	}
}

func TestSupervisorSocketsAreNeverReachedThroughALink(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, nil, os.Stderr)
	outside := filepath.Join(t.TempDir(), "other.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", outside)
	if err != nil {
		t.Fatal(err)
	}
	var reached atomic.Int32
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Add(1)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	if err := os.Symlink(outside, filepath.Join(c.linkDir(), controlSocketName)); err != nil {
		t.Fatal(err)
	}
	for _, head := range []*hostproto.RequestHead{controlHead(c.id, http.MethodGet, "/processes"), portHead(c.id, 8000, "/")} {
		got := data.forward(t, head, "")
		if got.err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING || !strings.Contains(got.err.GetMessage(), "not a socket") {
			t.Fatalf("through a link: %+v %v", got, got.err)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the linked socket answered %d requests", n)
	}
}

func TestAPreviewSyncWritesItsSourceThenItsBodyAndKeepsProgramsRunnable(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, nil, os.Stderr)
	write := func(path, body string, perm os.FileMode) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, []byte(body), perm)); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(c.workspaceDir(), "program"), "old", 0o700)
	write(filepath.Join(c.workspaceDir(), "config"), "old", 0o600)
	write(filepath.Join(c.workspaceDir(), "gone"), "old", 0o600)
	stored := t.TempDir()
	write(filepath.Join(stored, "program"), "new", 0o700)
	write(filepath.Join(stored, "config"), "stored", 0o600)

	var body bytes.Buffer
	archive := tar.NewWriter(&body)
	err := errors.Join(
		archive.WriteHeader(&tar.Header{Name: "config", Mode: 0o644, Size: int64(len("sent")), Typeflag: tar.TypeReg}),
		func() error { _, err := archive.Write([]byte("sent")); return err }(),
		archive.WriteHeader(&tar.Header{Name: "gone", Typeflag: tar.TypeReg, PAXRecords: map[string]string{removedRecord: "1"}}),
		archive.Close(),
	)
	if err != nil {
		t.Fatal(err)
	}
	call := data.assign(t, &hostproto.RequestHead{ContainerId: c.id, Kind: &hostproto.RequestHead_Sync{Sync: &hostproto.WorkspaceSync{Source: serveSource(t, stored)}}})
	defer close(call.done)
	if err := errors.Join(
		call.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: body.Bytes()}}),
		call.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}}),
	); err != nil {
		t.Fatal(err)
	}
	if synced := call.next(t).GetSynced(); synced.GetWritten() != 3 || synced.GetRemoved() != 1 {
		t.Fatalf("the sync wrote %d and removed %d files, want 3 and 1", synced.GetWritten(), synced.GetRemoved())
	}
	for name, want := range map[string]string{"program": "new", "config": "sent"} {
		if got, err := os.ReadFile(filepath.Join(c.workspaceDir(), name)); err != nil || string(got) != want {
			t.Errorf("%s holds %q (%v), want %q", name, got, err, want)
		}
	}
	if info, err := os.Stat(filepath.Join(c.workspaceDir(), "program")); err != nil || info.Mode()&0o111 == 0 {
		t.Errorf("the synced program cannot run: %v %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(c.workspaceDir(), "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed file is still there: %v", err)
	}
}

func strconvAtoi32(s string) (int32, error) {
	var n int32
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func TestPortTunnelKeepsBytesSentWithTheUpgrade(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(testkit.ShortDir(t), controlSocketName)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: "+supervisor.TunnelProtocol+"\r\nConnection: Upgrade\r\n\r\nearly")
		_ = conn.Close()
	}()
	conn, err := dialPort(t.Context(), func(ctx context.Context) (net.Conn, error) { return dialSupervisor(ctx, socket) }, 8000)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	got, _ := io.ReadAll(conn)
	if string(got) != "early" {
		t.Fatalf("read %q after the upgrade", got)
	}
}

func supervisorFront(t *testing.T, c *container, beforeAdmission bool) (full *atomic.Bool, asked *atomic.Int64) {
	t.Helper()
	full, asked = &atomic.Bool{}, &atomic.Int64{}
	serveSocket(t, c, httpSocketName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		if full.Load() {
			w.Header().Set(supervisor.BusyHeader, supervisor.BusyFull)
			http.Error(w, "every worker of the container is busy", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get(hostproto.AdmitHeader) != "" {
			asked.Add(1)
			if !beforeAdmission {
				w.WriteHeader(http.StatusContinue)
			}
		}
		n, _ := io.Copy(io.Discard, r.Body)
		_, _ = fmt.Fprintf(w, "read %d", n)
	}))
	return full, asked
}

const postedBytes = 256 << 10

func postHead(container string, held bool) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Held: held, Kind: &hostproto.RequestHead_Http{Http: &hostproto.HttpRequest{
		Method: http.MethodPost, Uri: "/upload", Host: "app.example",
		Headers: []*hostproto.Header{{Name: "Content-Length", Value: strconv.Itoa(postedBytes)}},
	}}}
}

func (c *forwardCall) next(t *testing.T) *hostproto.ForwardUp {
	t.Helper()
	type received struct {
		m   *hostproto.ForwardUp
		err error
	}
	got := make(chan received, 1)
	go func() {
		m, err := c.stream.Recv()
		got <- received{m, err}
	}()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("receive from the agent: %v", r.err)
		}
		return r.m
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the agent sent nothing")
		return nil
	}
}

func (c *forwardCall) sendBody(t *testing.T, size int) {
	t.Helper()
	for sent := 0; sent < size; sent += hostproto.ForwardChunk {
		chunk := make([]byte, min(hostproto.ForwardChunk, size-sent))
		if err := c.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: chunk}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}}); err != nil {
		t.Fatal(err)
	}
}

func TestAHeldRequestToAFullContainerIsRefusedBeforeItsBodyIsSent(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, &hostproto.HttpServing{}, os.Stderr)
	full, _ := supervisorFront(t, c, false)
	supervisorReady(t, c, true)
	full.Store(true)
	refused := data.assign(t, postHead(c.id, true))
	defer close(refused.done)
	if first := refused.next(t); first.GetError().GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY {
		t.Fatalf("a held request to a full container was answered %v with none of its body sent; want it refused as busy", first)
	}
}

func TestARequestThatIsNotHeldIsAnsweredWithItsResponseFirst(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, &hostproto.HttpServing{}, os.Stderr)
	supervisorFront(t, c, false)
	supervisorReady(t, c, true)
	const size = postedBytes
	call := data.assign(t, postHead(c.id, false))
	defer close(call.done)
	call.sendBody(t, size)
	first := call.next(t)
	if first.GetHead().GetStatus() != http.StatusOK {
		t.Fatalf("a request that was not held was first answered %v; want its response head", first)
	}
	if got := call.answer(t); got.body != fmt.Sprintf("read %d", size) {
		t.Fatalf("the request was answered %q; want all %d bytes of its body read", got.body, size)
	}
}

func TestAHeldRequestIsAskedOnlyOfASupervisorThatSaysItAdmits(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		admits bool
	}{
		{"a supervisor that says it admits", true},
		{"a supervisor from before admission, in a container adopted or restored", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			data, c := forwardingAgent(t, &hostproto.HttpServing{}, os.Stderr)
			_, asked := supervisorFront(t, c, !row.admits)
			supervisorReady(t, c, row.admits)
			const size = postedBytes
			call := data.assign(t, postHead(c.id, true))
			defer close(call.done)
			if first := call.next(t); first.GetAdmitted() == nil {
				t.Fatalf("a held request was answered %v with none of its body sent; want admitted", first)
			}
			call.sendBody(t, size)
			if got := call.answer(t); got.status != http.StatusOK || got.body != fmt.Sprintf("read %d", size) {
				t.Fatalf("the request was answered %+v; want 200 with all %d bytes of its body read", got, size)
			}
			if got := asked.Load() == 1; got != row.admits {
				t.Fatalf("the supervisor was asked to say when a worker has the request: %v; want %v", got, row.admits)
			}
		})
	}
}

type logWatch struct {
	words string
	seen  chan struct{}
}

func (w logWatch) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.words) {
		select {
		case w.seen <- struct{}{}:
		default:
		}
	}
	return os.Stderr.Write(p)
}

func TestARequestWhileTheSupervisorIsAwayForACheckpointIsServedOnceItReattaches(t *testing.T) {
	t.Parallel()
	held := logWatch{words: "waits for the supervisor to reattach", seen: make(chan struct{}, 1)}
	data, c := forwardingAgent(t, &hostproto.HttpServing{}, held)
	front := func() (*http.Server, error) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(c.linkDir(), httpSocketName))
		if err != nil {
			return nil, err
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "served") }), ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
		return server, nil
	}
	ready := &hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Ready{Ready: &hostproto.SlotsReady{}}}
	away, err := front()
	if err != nil {
		t.Fatal(err)
	}
	stream, err := linkClient(t, c.link.path).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(ready); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the container serves once its supervisor said it is ready", func() bool {
		serves, _ := c.servesHTTP()
		return serves
	})
	go func() {
		for {
			command, err := stream.Recv()
			if err != nil {
				t.Errorf("the supervisor was sent no detach: %v", err)
				return
			}
			if command.GetDetach() != nil {
				break
			}
		}
		_ = away.Close()
		_ = stream.Send(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Detached{Detached: &hostproto.Detached{}}})
	}()
	reattach, err := c.detachForCheckpoint(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		select {
		case <-held.seen:
		case <-t.Context().Done():
			return
		}
		if err := reattach(); err != nil {
			t.Error(err)
			return
		}
		if _, err := front(); err != nil {
			t.Error(err)
			return
		}
		back, err := linkClient(t, c.link.path).Connect(t.Context())
		if err == nil {
			err = back.Send(ready)
		}
		if err != nil {
			t.Error(err)
		}
	}()
	head := &hostproto.RequestHead{ContainerId: c.id, Kind: &hostproto.RequestHead_Http{Http: &hostproto.HttpRequest{Method: http.MethodGet, Uri: "/", Host: "app.example"}}}
	if got := data.forward(t, head, ""); got.status != http.StatusOK || got.body != "served" {
		t.Fatalf("a request sent while the supervisor was away for a checkpoint was answered %d %q, refused %v; want it held and served once the supervisor reattached", got.status, got.body, got.err)
	}
}
