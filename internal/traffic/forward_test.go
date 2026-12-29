package traffic_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic"
	"github.com/AmbientWare/lazycloud/internal/traffic/traffictest"
)

// host is a machine whose containers' supervisors the test plays.
type host struct {
	edge   *traffictest.Edge
	server *traffictest.API
	config traffic.Config
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{edge: traffictest.NewEdge(), server: traffictest.NewAPI()}
	listener := testkit.Listen(t)
	server := grpc.NewServer()
	h.edge.Register(server)
	h.server.Register(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	h.config = traffictest.Config(t, listener.Addr().String())
	return h
}

func (h *host) dir(container string) string { return filepath.Join(h.config.SocketDir, container) }

// serving is a host whose one container's supervisor answers socket with
// handler.
func serving(t *testing.T, socket string, handler http.HandlerFunc) (*traffictest.Edge, string) {
	t.Helper()
	h := newHost(t)
	id := uuid.NewString()
	traffictest.ServeSocket(t, h.dir(id), socket, handler)
	traffictest.Start(t, h.config, os.Stderr).Tell(t, running(id))
	return h.edge, id
}

func running(containers ...string) *hostproto.TrafficState {
	state := &hostproto.TrafficState{}
	for _, id := range containers {
		state.Containers = append(state.Containers, &hostproto.TrafficContainer{ContainerId: id})
	}
	return state
}

func TestControlAndPortRequestsReachTheSupervisorSocket(t *testing.T) {
	t.Parallel()
	var dropped atomic.Int32
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "drop" {
			dropped.Add(1)
			panic(http.ErrAbortHandler)
		}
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
	port := int32(netip.MustParseAddrPort(app.Listener.Addr().String()).Port())
	edge, id := serving(t, traffic.ControlSocket, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/ports/"+strconv.Itoa(int(port)) && r.Header.Get("Upgrade") == supervisor.TunnelProtocol:
			traffictest.TunnelTo(t, w, r, app.Listener.Addr().String())
		case strings.HasPrefix(r.URL.Path, "/ports/"):
			http.Error(w, `{"code":"unavailable","message":"connection refused"}`, http.StatusBadGateway)
		default:
			body, _ := io.ReadAll(r.Body)
			_, _ = fmt.Fprintf(w, "control saw %s %s %s", r.Method, r.URL.RequestURI(), body)
		}
	})

	got := edge.Send(t, traffictest.Control(id, http.MethodPost, "/files/find?path=/workspace"), `{"pattern":"x"}`)
	if got.Status != http.StatusOK || got.Body != `control saw POST /files/find?path=/workspace {"pattern":"x"}` {
		t.Fatalf("control request: %+v", got)
	}
	got = edge.Send(t, traffictest.Port(id, port, "/index.html?q=1"), "")
	if got.Status != http.StatusOK || got.Body != "port saw GET /index.html?q=1 for pod.example" {
		t.Fatalf("port request: %+v", got)
	}
	got = edge.Send(t, traffictest.Port(id, port, "/ws", traffictest.Upgrade("drop")...), "")
	if n := dropped.Load(); n != 1 || got.Err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED {
		t.Fatalf("an upgrade the port dropped unanswered reached it %d times and ended %+v; want once, failed", n, got)
	}

	call := edge.Tunnel(t, traffictest.Port(id, port, "/ws", traffictest.Upgrade("echo")...))
	if err := call.Stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: []byte("hello\n")}}); err != nil {
		t.Fatal(err)
	}
	var echoed strings.Builder
	for !strings.HasSuffix(echoed.String(), "\n") {
		echoed.Write(call.Next(t).GetData())
	}
	if echoed.String() != "echo hello\n" {
		t.Fatalf("tunnel echoed %q", echoed.String())
	}

	refused := edge.Send(t, traffictest.Port(id, 1, "/"), "")
	if refused.Err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING || !strings.Contains(refused.Err.GetMessage(), "connection refused") {
		t.Fatalf("refused port: %+v", refused)
	}
	unknown := edge.Send(t, traffictest.Control(uuid.NewString(), http.MethodGet, "/processes"), "")
	if unknown.Err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING {
		t.Fatalf("unknown container: %+v", unknown)
	}
}

func TestALeavingServerGetsTheAnswerToARequestItGave(t *testing.T) {
	t.Parallel()
	asked, finish := make(chan struct{}), make(chan struct{})
	edge, id := serving(t, traffic.ControlSocket, func(w http.ResponseWriter, _ *http.Request) {
		close(asked)
		<-finish
		_, _ = io.WriteString(w, "answered")
	})
	call := edge.Assign(t, traffictest.Control(id, http.MethodGet, "/"))
	defer call.End()
	call.SendBody(t, nil)
	<-asked
	for _, listen := range []string{"first", "next"} {
		select {
		case edge.EndListen <- struct{}{}:
		case <-time.After(testkit.WaitLimit):
			t.Fatalf("the host's %s Listen call did not come", listen)
		}
	}
	close(finish)
	if got := call.Answer(t); got.Body != "answered" {
		t.Fatalf("the request was answered %+v", got)
	}
}

func TestATunnelsCallerReadsTheReplyAfterItEndsWhatItSends(t *testing.T) {
	t.Parallel()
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
	edge, id := serving(t, traffic.ControlSocket, func(w http.ResponseWriter, r *http.Request) {
		traffictest.TunnelTo(t, w, r, app.Addr().String())
	})
	call := edge.Tunnel(t, traffictest.Control(id, http.MethodGet, "/ports/8000", traffictest.Upgrade(supervisor.TunnelProtocol)...))
	call.SendBody(t, []byte("the question"))
	if got := call.Answer(t); got.Body != "answer to the question" {
		t.Fatalf("a caller that ended what it sent was answered %+v", got)
	}
}

func TestSupervisorSocketsAreNeverReachedThroughALink(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	id, outside := uuid.NewString(), uuid.NewString()
	var reached atomic.Int32
	traffictest.ServeSocket(t, h.dir(outside), traffic.ControlSocket, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Add(1)
	}))
	if err := os.MkdirAll(h.dir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(h.dir(outside), traffic.ControlSocket), filepath.Join(h.dir(id), traffic.ControlSocket)); err != nil {
		t.Fatal(err)
	}
	traffictest.Start(t, h.config, os.Stderr).Tell(t, running(id))
	for _, head := range []*hostproto.RequestHead{traffictest.Control(id, http.MethodGet, "/processes"), traffictest.Port(id, 8000, "/")} {
		got := h.edge.Send(t, head, "")
		if got.Err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING || !strings.Contains(got.Err.GetMessage(), "not a socket") {
			t.Fatalf("through a link: %+v", got)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the linked socket answered %d requests", n)
	}
}

// front is a supervisor that says when a worker has a request, or with
// beforeAdmission one from before that.
func front(beforeAdmission bool) (handler http.HandlerFunc, full *atomic.Bool, asked *atomic.Int64) {
	full, asked = &atomic.Bool{}, &atomic.Int64{}
	return func(w http.ResponseWriter, r *http.Request) {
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
	}, full, asked
}

const postedBytes = 256 << 10

func post(container string, held bool) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Held: held, Kind: &hostproto.RequestHead_Http{Http: &hostproto.HttpRequest{
		Method: http.MethodPost, Uri: "/upload", Host: "app.example",
		Headers: []*hostproto.Header{{Name: "Content-Length", Value: strconv.Itoa(postedBytes)}},
	}}}
}

func admitting(container string, admits bool) *hostproto.TrafficState {
	return &hostproto.TrafficState{Containers: []*hostproto.TrafficContainer{{ContainerId: container, Admits: &admits}}}
}

func TestAHeldRequestToAFullContainerIsRefusedBeforeItsBodyIsSent(t *testing.T) {
	t.Parallel()
	h, id := newHost(t), uuid.NewString()
	handler, full, _ := front(false)
	full.Store(true)
	traffictest.ServeSocket(t, h.dir(id), traffic.HTTPSocket, handler)
	traffictest.Start(t, h.config, os.Stderr).Tell(t, admitting(id, true))
	refused := h.edge.Assign(t, post(id, true))
	defer refused.End()
	if first := refused.Next(t); first.GetError().GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY {
		t.Fatalf("a held request to a full container was answered %v with none of its body sent; want it refused as busy", first)
	}
}

func TestOnlyAHeldRequestIsAdmittedAndOnlyASupervisorThatSaysItAdmitsIsAsked(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name         string
		held, admits bool
	}{
		{"held, by a supervisor that says it admits", true, true},
		{"held, by a supervisor from before admission, in a container adopted or restored", true, false},
		{"not held", false, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			h, id := newHost(t), uuid.NewString()
			handler, _, asked := front(!row.admits)
			traffictest.ServeSocket(t, h.dir(id), traffic.HTTPSocket, handler)
			traffictest.Start(t, h.config, os.Stderr).Tell(t, admitting(id, row.admits))
			call := h.edge.Assign(t, post(id, row.held))
			defer call.End()
			if row.held {
				if first := call.Next(t); first.GetAdmitted() == nil {
					t.Fatalf("a held request was answered %v with none of its body sent; want admitted", first)
				}
			}
			call.SendBody(t, make([]byte, postedBytes))
			if got := call.Answer(t); got.Status != http.StatusOK || got.Body != fmt.Sprintf("read %d", postedBytes) {
				t.Fatalf("the request was answered %+v; want all %d bytes of its body read", got, postedBytes)
			}
			if got, want := asked.Load() == 1, row.held && row.admits; got != want {
				t.Fatalf("the supervisor was asked to say when a worker has the request: %v; want %v", got, want)
			}
		})
	}
}

func TestAHeldRequestWaitsForASupervisorThatHasNotSaidWhetherItAdmits(t *testing.T) {
	t.Parallel()
	h, id := newHost(t), uuid.NewString()
	handler, _, asked := front(false)
	traffictest.ServeSocket(t, h.dir(id), traffic.HTTPSocket, handler)
	program := traffictest.Start(t, h.config, os.Stderr)
	program.Tell(t, running(id))
	call := h.edge.Assign(t, post(id, true))
	defer call.End()
	program.Tell(t, admitting(id, true))
	if first := call.Next(t); first.GetAdmitted() == nil || asked.Load() != 1 {
		t.Fatalf("the held request was answered %v and its supervisor asked %d times; want the supervisor to admit it", first, asked.Load())
	}
}
