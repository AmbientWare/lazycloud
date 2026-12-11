package agent

import (
	"bufio"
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

func newForwardingAgent(t *testing.T) (*dataServer, *container) {
	t.Helper()
	return forwardingAgent(t, nil)
}

// forwardingAgent is an agent with one ready container, which serves HTTP
// when serving is set.
func forwardingAgent(t *testing.T, serving *hostproto.HttpServing) (*dataServer, *container) {
	t.Helper()
	server := newHostServer()
	a, conn := newTestAgent(t, server)
	c := a.newContainer(uuid.NewString(), "", 1, serving, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	c.started, c.admits = true, true
	a.containers[c.id] = c
	data := &dataLink{a: a, client: hostproto.NewHostDataClient(conn)}
	a.goOwned(data.run)
	if err := os.MkdirAll(c.linkDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	return server.data, c
}

func serveControl(t *testing.T, c *container, handler http.Handler) {
	t.Helper()
	serveSocket(t, c, controlSocketName, handler)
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
	data, c := newForwardingAgent(t)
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
	serveControl(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	data, c := newForwardingAgent(t)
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
	serveControl(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	data, c := newForwardingAgent(t)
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
	conn, err := dialPort(t.Context(), socket, 8000)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	got, _ := io.ReadAll(conn)
	if string(got) != "early" {
		t.Fatalf("read %q after the upgrade", got)
	}
}

// supervisorFront answers on the container's HTTP socket as the supervisor
// does: while full it refuses as busy without reading the body, otherwise
// it says that a worker has the request when asked, reads the body and
// answers with its length. One from before admission is never heard to say.
func supervisorFront(t *testing.T, c *container, beforeAdmission bool) (full *atomic.Bool) {
	t.Helper()
	full = &atomic.Bool{}
	serveSocket(t, c, httpSocketName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		if full.Load() {
			w.Header().Set(supervisor.BusyHeader, supervisor.BusyFull)
			http.Error(w, "every worker of the container is busy", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get(supervisor.AdmitHeader) != "" && !beforeAdmission {
			w.WriteHeader(http.StatusContinue)
		}
		n, _ := io.Copy(io.Discard, r.Body)
		_, _ = fmt.Fprintf(w, "read %d", n)
	}))
	return full
}

// postedBytes is the length of the body the posts below carry: more than the
// edge keeps to send again.
const postedBytes = 256 << 10

// postHead is the head of a POST with a body of postedBytes to the
// container's workload, held by the edge or not.
func postHead(container string, held bool) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Held: held, Kind: &hostproto.RequestHead_Http{Http: &hostproto.HttpRequest{
		Method: http.MethodPost, Uri: "/upload", Host: "app.example",
		Headers: []*hostproto.Header{{Name: "Content-Length", Value: strconv.Itoa(postedBytes)}},
	}}}
}

// next returns the agent's next message on the call.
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

// sendBody sends the call a body of size bytes and its end.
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

// The edge holds a request's body until the agent says the container took
// the request, so that a refused request is still whole. The agent answers
// with nothing of the body sent: busy for a full container, admitted for
// one with room, and only then is it sent the body.
func TestAHeldRequestIsRefusedOrAdmittedBeforeItsBodyIsSent(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, &hostproto.HttpServing{})
	full := supervisorFront(t, c, false)
	const size = postedBytes

	full.Store(true)
	refused := data.assign(t, postHead(c.id, true))
	if first := refused.next(t); first.GetError().GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY {
		t.Fatalf("a held request to a full container was answered %v with none of its body sent; want it refused as busy", first)
	}
	close(refused.done)

	full.Store(false)
	call := data.assign(t, postHead(c.id, true))
	defer close(call.done)
	if first := call.next(t); first.GetAdmitted() == nil || first.GetAdmitted().GetUnconfirmed() {
		t.Fatalf("a held request to a container with room was answered %v with none of its body sent; want admitted", first)
	}
	call.sendBody(t, size)
	if got := call.answer(t); got.status != http.StatusOK || got.body != fmt.Sprintf("read %d", size) {
		t.Fatalf("the admitted request was answered %+v; want 200 with all %d bytes of its body read", got, size)
	}
}

// An edge from before admission sends the body with the head and takes the
// first message as the response: the agent reads the body at once and never
// says admitted.
func TestARequestThatIsNotHeldIsAnsweredWithItsResponseFirst(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, &hostproto.HttpServing{})
	supervisorFront(t, c, false)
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

// A container started by an agent from before admission outlives that
// agent's update, and its supervisor cannot say that a worker has a request.
// The agent tells the edge to send a held request's body without that
// promise, so the edge treats the request as it treats one to an older
// agent.
func TestAHeldRequestToAContainerFromBeforeAdmissionIsAdmittedUnconfirmed(t *testing.T) {
	t.Parallel()
	data, c := forwardingAgent(t, &hostproto.HttpServing{})
	c.admits = false
	supervisorFront(t, c, true)
	const size = postedBytes
	call := data.assign(t, postHead(c.id, true))
	defer close(call.done)
	if first := call.next(t); !first.GetAdmitted().GetUnconfirmed() {
		t.Fatalf("a held request to a container from before admission was answered %v; want admitted, unconfirmed", first)
	}
	call.sendBody(t, size)
	if got := call.answer(t); got.status != http.StatusOK || got.body != fmt.Sprintf("read %d", size) {
		t.Fatalf("the request was answered %+v; want 200 with all %d bytes of its body read", got, size)
	}
}
