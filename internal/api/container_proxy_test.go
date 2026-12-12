package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type controlCall struct {
	method, uri string
	header      http.Header
	body        []byte
}

type calledStream struct {
	grpc.ServerStream
	ctx   context.Context
	call  controlCall
	whole chan struct{}
	calls chan<- controlCall
	sent  int
}

func (s *calledStream) Context() context.Context { return s.ctx }

func (s *calledStream) Send(down *hostproto.ForwardDown) error {
	switch body := down.GetBody().(type) {
	case *hostproto.ForwardDown_Head:
		request := body.Head.GetControl()
		s.call = controlCall{method: request.GetMethod(), uri: request.GetUri(), header: http.Header{}}
		hostproto.HeadersIn(s.call.header, request.GetHeaders())
	case *hostproto.ForwardDown_Data:
		s.call.body = append(s.call.body, body.Data...)
	case *hostproto.ForwardDown_End:
		s.calls <- s.call
		close(s.whole)
	}
	return nil
}

func (s *calledStream) Recv() (*hostproto.ForwardUp, error) {
	select {
	case <-s.whole:
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
	s.sent++
	switch s.sent {
	case 1:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: http.StatusOK, Headers: hostproto.HeadersOut(http.Header{
			"Content-Type": {"text/plain"}, "Content-Disposition": {"attachment"}, "X-Supervisor": {"its own"},
		})}}}, nil
	case 2:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Data{Data: []byte("done")}}, nil
	case 3:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}, nil
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

type hostStream = grpc.BidiStreamingServer[hostproto.ForwardUp, hostproto.ForwardDown]

func (e *env) readyContainer(t *testing.T) (container, host uuid.UUID) {
	t.Helper()
	release := e.deploy().Releases[0]
	host = dbtest.NewHost(t, e.pool, 4000, 1<<32)
	container = dbtest.One[uuid.UUID](t, e.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
select w.id, r.id, r.workload_id, 'ready', $2, now(), 1, 1000, 1 << 28 from releases r, workspaces w
where r.id = $1 and w.name = 'acme' returning id`, release.Id, host)
	return container, host
}

func (e *env) parkStreams(t *testing.T, host uuid.UUID, newStream func(context.Context) hostStream) {
	t.Helper()
	var running sync.WaitGroup
	t.Cleanup(running.Wait)
	running.Go(func() { _ = e.edge.Run(t.Context()) })
	hosts := e.edge.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(host), true })
	running.Go(func() {
		for t.Context().Err() == nil {
			ctx, cancel := context.WithCancel(t.Context())
			_ = hosts.Forward(newStream(ctx))
			cancel()
		}
	})
}

func (e *env) containerOnHost(t *testing.T, newStream func(context.Context) hostStream) uuid.UUID {
	t.Helper()
	container, host := e.readyContainer(t)
	e.parkStreams(t, host, newStream)
	return container
}

type silentStream struct {
	grpc.ServerStream
	ctx   context.Context
	taken chan<- struct{}
}

func (s *silentStream) Context() context.Context { return s.ctx }

func (s *silentStream) Send(down *hostproto.ForwardDown) error {
	if down.GetHead() != nil {
		s.taken <- struct{}{}
	}
	return nil
}

func (s *silentStream) Recv() (*hostproto.ForwardUp, error) {
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

type failingStream struct {
	grpc.ServerStream
	ctx   context.Context
	taken chan struct{}
	fail  func() (*hostproto.ForwardUp, error)
}

func (s *failingStream) Context() context.Context { return s.ctx }

func (s *failingStream) Send(down *hostproto.ForwardDown) error {
	if down.GetHead() != nil {
		close(s.taken)
	}
	return nil
}

func (s *failingStream) Recv() (*hostproto.ForwardUp, error) {
	select {
	case <-s.taken:
		return s.fail()
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func TestACallOnAContainerItsHostFailsIsABadGateway(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		fail func() (*hostproto.ForwardUp, error)
	}{
		{"the host's stream breaks", func() (*hostproto.ForwardUp, error) { return nil, errors.New("the host's connection broke") }},
		{"the container fails the request", func() (*hostproto.ForwardUp, error) {
			return hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, "the control API crashed"), nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			container := e.containerOnHost(t, func(ctx context.Context) hostStream {
				return &failingStream{ctx: ctx, taken: make(chan struct{}), fail: c.fail}
			})
			var answer apitypes.Error
			if status := e.do("GET", "/v1/workspaces/acme/containers/"+container.String()+"/processes", e.owner, nil, &answer); status != http.StatusBadGateway {
				t.Fatalf("answered %d %+v; want 502", status, answer)
			}
		})
	}
}

func TestACallOnAContainerWhoseCallerLeftIsNotAFailure(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	taken := make(chan struct{}, 1)
	container := e.containerOnHost(t, func(ctx context.Context) hostStream { return &silentStream{ctx: ctx, taken: taken} })
	conn := e.dial(t)
	if _, err := fmt.Fprintf(conn, "GET /v1/workspaces/acme/containers/%s/processes HTTP/1.1\r\nHost: api.test\r\nAuthorization: Bearer %s\r\n\r\n", container, e.owner); err != nil {
		t.Fatal(err)
	}
	<-taken
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 499 || strings.Contains(e.warnings.String(), "level=ERROR") {
		t.Fatalf("answered %d and logged %q; want 499 and no error", resp.StatusCode, e.warnings)
	}
}

func TestACallOnAContainerReachesItsControlAPIWholeAndIsAnsweredByIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	calls := make(chan controlCall, 1)
	container := e.containerOnHost(t, func(ctx context.Context) hostStream {
		return &calledStream{ctx: ctx, whole: make(chan struct{}), calls: calls}
	})
	address := strings.TrimPrefix(e.url, "http://")
	path := "/v1/workspaces/acme/containers/" + container.String()
	upload := bytes.Repeat([]byte("u"), 128<<10)
	for _, c := range []struct {
		name, method, operation, contentType string
		body                                 []byte
		same                                 func([]byte) bool
	}{
		{"an upload sent in two parts", "PUT", "/files/content?path=/data/model.bin&mode=384", "application/octet-stream", upload,
			func(got []byte) bool { return bytes.Equal(got, upload) }},
		{"a process to start", "POST", "/processes", "application/json", []byte(`{"args":["ls","-l"]}`), func(got []byte) bool {
			var process apitypes.ProcessRequest
			return json.Unmarshal(got, &process) == nil && slices.Equal(process.Args, []string{"ls", "-l"})
		}},
	} {
		conn := e.dial(t)
		head := fmt.Sprintf("%s %s%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n",
			c.method, path, c.operation, address, e.owner, c.contentType, len(c.body))
		half := len(c.body) / 2
		if _, err := io.WriteString(conn, head+string(c.body[:half])); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(c.body[half:]); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("no answer to %s: %v", c.name, err)
		}
		answer, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || string(answer) != "done" {
			t.Fatalf("%s answered %d %q (%v); want the container's 200 and its body", c.name, resp.StatusCode, answer, err)
		}
		if resp.Header.Get("Content-Disposition") != "attachment" || resp.Header.Get("Content-Type") != "text/plain" || resp.Header.Get("X-Supervisor") != "" {
			t.Fatalf("%s answered with headers %v; want the container's Content-Type and Content-Disposition and not its X-Supervisor", c.name, resp.Header)
		}
		got := <-calls
		if got.method != c.method || got.uri != c.operation || got.header.Get("Content-Type") != c.contentType || !c.same(got.body) {
			t.Fatalf("for %s the container was sent %s %s as %s with %d bytes, %.60q; want %s %s as %s with what the caller sent",
				c.name, got.method, got.uri, got.header.Get("Content-Type"), len(got.body), got.body, c.method, c.operation, c.contentType)
		}
		if got.header.Get("Authorization") != "" {
			t.Fatalf("for %s the container was sent the caller's credential", c.name)
		}
	}
}

func TestAnAppRequestWhoseAccessEndsIsAnsweredItsRefusal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	admin := e.token("admin@example.com", true)
	workspace := dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'")
	host := dbtest.NewHost(t, e.pool, 4000, 1<<32)
	dbtest.Exec(t, e.pool, `
with w as (insert into workloads (app_id, kind, name, desired_state)
           select id, 'asgi', 'web', 'active' from apps where name = 'reports' returning id),
     route as (insert into http_routes (workload_id, subdomain) select id, $1 from w),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, '{}'::jsonb, sha256('web'), sha256('src') from w returning id, workload_id),
     c as (insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
           select $2, r.id, r.workload_id, 'ready', $3, now(), 1, 1000, 1 << 28 from r)
select 1`, control.Subdomain(workspace, "reports", "web", apitypes.WorkloadKindAsgi), workspace, host)
	dbtest.Exec(t, e.pool, "update workloads set active_release_id = (select id from releases where workload_id = workloads.id) where name = 'web'")
	taken := make(chan struct{}, 1)
	e.parkStreams(t, host, func(ctx context.Context) hostStream { return &silentStream{ctx: ctx, taken: taken} })

	for n, c := range []struct {
		ending string
		end    func(user uuid.UUID) (method, path, token string, body any)
		want   int
	}{
		{"the member is removed", func(user uuid.UUID) (string, string, string, any) {
			return "DELETE", "/v1/workspaces/acme/members/" + user.String(), e.owner, nil
		}, http.StatusForbidden},
		{"the account is disabled", func(user uuid.UUID) (string, string, string, any) {
			return "PATCH", "/v1/users/" + user.String(), admin, map[string]string{"status": "disabled"}
		}, http.StatusUnauthorized},
	} {
		token, user := e.member(fmt.Sprintf("member-%d@example.com", n))
		type answer struct {
			status  int
			request string
		}
		answered := make(chan answer, 1)
		go func() {
			resp, err := e.send("GET", "/v1/workspaces/acme/apps/reports/workloads/asgi/web/invoke/", token, nil, nil)
			if err != nil {
				t.Error(err)
				answered <- answer{}
				return
			}
			_ = resp.Body.Close()
			answered <- answer{resp.StatusCode, resp.Header.Get("X-Request-Id")}
		}()
		select {
		case <-taken:
		case <-answered:
			t.Fatalf("when %s the request was answered before it reached the app", c.ending)
		case <-time.After(testkit.WaitLimit):
			t.Fatalf("when %s the request never reached the app", c.ending)
		}
		method, path, by, body := c.end(user)
		if status := e.do(method, path, by, body, nil); status >= 300 {
			t.Fatalf("%s: %s %s answered %d", c.ending, method, path, status)
		}
		got := <-answered
		recorded := testkit.Await(t, "the request is recorded", func() (int, bool) {
			status := dbtest.One[int](t, e.pool, "select coalesce(max(status), 0) from http_requests where id::text = $1", got.request)
			return status, status != 0
		})
		if got.status != c.want || recorded != c.want {
			t.Fatalf("when %s the request answered %d and was recorded %d; want %d", c.ending, got.status, recorded, c.want)
		}
	}
}

func TestAnErrorOfAnAppOrContainerCallThroughTheAPIIsTheContractsError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	container := e.containerOnHost(t, func(ctx context.Context) hostStream {
		return &failingStream{ctx: ctx, taken: make(chan struct{}), fail: func() (*hostproto.ForwardUp, error) {
			return nil, errors.New("the host's connection broke")
		}}
	})
	contractError := document.Components.Schemas["Error"].Value
	for _, c := range []struct {
		kind, path string
		status     int
	}{
		{"a workload", "/v1/workspaces/acme/apps/reports/workloads/asgi/missing/invoke/", http.StatusNotFound},
		{"a container call", "/v1/workspaces/acme/containers/" + container.String() + "/processes", http.StatusBadGateway},
	} {
		resp, err := e.send("GET", c.path, e.owner, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var answer any
		err = json.NewDecoder(resp.Body).Decode(&answer)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != c.status {
			t.Errorf("%s answered %d (%v); want %d", c.kind, resp.StatusCode, err, c.status)
			continue
		}
		if err := contractError.VisitJSON(answer); err != nil {
			t.Errorf("%s answered %v, which is not the contract's Error: %v", c.kind, answer, err)
		}
	}
}

func TestAShellContainerStopsWhenItsLastShellClosesHoweverItCloses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	container, host := e.readyContainer(t)
	dbtest.Exec(t, e.pool, "update containers set purpose = 'shell', keep_warm_seconds = 30, active_until = now() + interval '30 seconds' where id = $1", container)
	newStream := func(ctx context.Context) hostStream {
		return &containerStream{ctx: ctx, up: make(chan *hostproto.ForwardUp, 3)}
	}
	e.parkStreams(t, host, newStream)
	var second sync.WaitGroup
	t.Cleanup(second.Wait)
	hosts := e.edge.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(host), true })
	second.Go(func() {
		for t.Context().Err() == nil {
			ctx, cancel := context.WithCancel(t.Context())
			_ = hosts.Forward(newStream(ctx))
			cancel()
		}
	})
	open := func() *websocket.Conn {
		t.Helper()
		conn, resp, err := websocket.Dial(t.Context(), e.url+"/v1/workspaces/acme/containers/"+container.String()+"/shell",
			&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.owner}}})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		conn.SetReadLimit(relayed)
		if _, _, err := conn.Read(t.Context()); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	closed, broken := open(), open()
	defer func() { _ = broken.CloseNow() }()
	if err := closed.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	testkit.Await(t, "the closed shell's lease ends", func() (int, bool) {
		ended := dbtest.One[int](t, e.pool, "select count(*)::int from container_leases where container_id = $1 and expires_at <= now()", container)
		return ended, ended == 1
	})
	if state := dbtest.One[string](t, e.pool, "select state from containers where id = $1", container); state != "ready" {
		t.Fatalf("with a shell still open the container is %s; want ready", state)
	}
	_ = broken.CloseNow()
	testkit.Await(t, "the container drains once its last shell's connection breaks", func() (string, bool) {
		state := dbtest.One[string](t, e.pool, "select state from containers where id = $1", container)
		return state, state == "draining"
	})
}
