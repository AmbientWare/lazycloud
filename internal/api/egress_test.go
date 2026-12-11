package api_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// relayed is how many bytes a container of containerStream sends its caller.
const relayed = 32 << 10

// containerStream is one host stream whose container sends relayed bytes:
// as a response body, as one WebSocket message, or down a raw tunnel, by
// what the request asks for.
type containerStream struct {
	grpc.ServerStream
	ctx context.Context
	up  chan *hostproto.ForwardUp
}

func (s *containerStream) Context() context.Context { return s.ctx }

func (s *containerStream) Send(down *hostproto.ForwardDown) error {
	request := down.GetHead().GetControl()
	if request == nil {
		return nil
	}
	asked := http.Header{}
	hostproto.HeadersIn(asked, request.GetHeaders())
	status, answer, data := http.StatusOK, http.Header{}, make([]byte, relayed)
	if upgrade := asked.Get("Upgrade"); upgrade != "" {
		status = http.StatusSwitchingProtocols
		answer.Set("Connection", "Upgrade")
		answer.Set("Upgrade", upgrade)
		if upgrade == "websocket" {
			accept := sha1.Sum([]byte(asked.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			answer.Set("Sec-WebSocket-Accept", base64.StdEncoding.EncodeToString(accept[:]))
			// One unmasked binary frame with a 16-bit length.
			data = append([]byte{0x82, 126, byte(relayed >> 8), byte(relayed & 0xff)}, data...)
		}
	}
	s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: int32(status), Headers: hostproto.HeadersOut(answer)}}}
	s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Data{Data: data}}
	if status == http.StatusOK {
		s.up <- &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}
	}
	return nil
}

func (s *containerStream) Recv() (*hostproto.ForwardUp, error) {
	select {
	case up := <-s.up:
		return up, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// The API relays what a container sends its caller as the edge relays a
// response, so those bytes are the workload's egress the same way. What it
// sends another container of the platform never leaves the platform.
func TestWhatAContainerSendsACallerThroughTheAPIIsBilledAsItsEgress(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	release := e.deploy().Releases[0]
	host := dbtest.NewHost(t, e.pool, 4000, 1<<32)
	function := dbtest.One[uuid.UUID](t, e.pool, "select workload_id from releases where id = $1", release.Id)
	container := dbtest.One[uuid.UUID](t, e.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
select w.id, r.id, r.workload_id, 'ready', $2, now(), 1, 1000, 1 << 28 from releases r, workspaces w
where r.id = $1 and w.name = 'acme' returning id`, release.Id, host)
	pod := dbtest.One[uuid.UUID](t, e.pool, `
with w as (insert into workloads (app_id, kind, name, desired_state)
           select app_id, 'pod', 'box', 'active' from workloads where id = $1 returning id),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, '{"pod": {"ssh": true}}'::jsonb, sha256('pod'), sha256('src') from w returning id, workload_id),
     c as (insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
           select ws.id, r.id, r.workload_id, 'ready', $2, now(), 1, 1000, 1 << 28 from r, workspaces ws where ws.name = 'acme')
select workload_id from r`, function, host)
	dbtest.Exec(t, e.pool, "update workloads set active_release_id = (select id from releases where workload_id = $1) where id = $1", pod)

	var running sync.WaitGroup
	t.Cleanup(running.Wait)
	running.Go(func() { _ = e.edge.Run(t.Context()) })
	hosts := e.edge.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(host), true })
	running.Go(func() {
		for t.Context().Err() == nil {
			_ = hosts.Forward(&containerStream{ctx: t.Context(), up: make(chan *hostproto.ForwardUp, 3)})
		}
	})

	// socket opens the socket at path, reads one message and closes, which
	// gives the host stream back.
	socket := func(path string) int {
		t.Helper()
		conn, resp, err := websocket.Dial(t.Context(), e.url+path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.owner}}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.CloseNow() }()
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		conn.SetReadLimit(relayed)
		_, data, err := conn.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return len(data)
	}
	containerPath := "/v1/workspaces/acme/containers/" + container.String()
	// The container's own read of an instance it started comes first: were
	// it billed, its bytes would be written no later than the next read's.
	creator := dbtest.One[uuid.UUID](t, e.pool, `
with c as (insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
           select workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes
           from containers where id = $1 returning id),
     started as (update containers set created_by_container = c.id from c where containers.id = $1)
select id from c`, container)
	workspace := dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'")
	inside := api.WithContainer(t.Context(), identity.ContainerPrincipal{
		Container: creator, Workspace: identity.Workspace{ID: identity.WorkspaceID(workspace), Name: "acme", State: identity.WorkspaceActive},
	})
	read := httptest.NewRecorder()
	e.containerAPI.ServeHTTP(read, httptest.NewRequestWithContext(inside, "GET", containerPath+"/files/content?path=/data.bin", nil))
	if read.Code != http.StatusOK || read.Body.Len() != relayed {
		t.Fatalf("the creating container's file read answered %d with %d bytes; want 200 with %d", read.Code, read.Body.Len(), relayed)
	}
	want := map[uuid.UUID]int64{}
	for _, c := range []struct {
		name     string
		workload uuid.UUID
		receive  func() int
	}{
		{"a file", function, func() int {
			resp, err := e.send("GET", containerPath+"/files/content?path=/data.bin", e.owner, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			n, err := io.Copy(io.Discard, resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("the file read answered %d: %v", resp.StatusCode, err)
			}
			return int(n)
		}},
		{"a shell's output", function, func() int { return socket(containerPath + "/shell") }},
		{"an SSH tunnel", pod, func() int { return socket("/v1/workspaces/acme/apps/reports/workloads/pod/box/ssh") }},
	} {
		if got := c.receive(); got != relayed {
			t.Fatalf("%s gave the caller %d bytes; want the %d the container sent", c.name, got, relayed)
		}
		want[c.workload] += relayed
		billed := e.awaitEgress(c.name+" is billed", workspace, c.workload, want[c.workload])
		if billed != want[c.workload] {
			t.Fatalf("after %s its workload is billed %d bytes of egress; want %d, the %d bytes of each thing sent to a caller outside the platform",
				c.name, billed, want[c.workload], relayed)
		}
	}
}

// awaitEgress returns what workload is billed for egress once that is at
// least want bytes.
func (e *env) awaitEgress(what string, workspace, workload uuid.UUID, want int64) int64 {
	e.t.Helper()
	return testkit.Await(e.t, what, func() (int64, bool) {
		billed := dbtest.One[int64](e.t, e.pool, `
select coalesce(sum(q.bytes), 0)::bigint from egress_quarters q join workloads w on w.id = q.workload_id and w.app_id = q.app_id
where q.workload_id = $1 and q.workspace_id = $2`, workload, workspace)
		return billed, billed >= want
	})
}

const functionPath = "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales"

// returned is the JSON value every task of a resultFunction returns.
var returned = `"` + strings.Repeat("r", relayed) + `"`

// resultFunction is a deployed function whose egress is being written.
type resultFunction struct {
	*env
	workspace, workload, container uuid.UUID
	host                           compute.HostID
	claims                         *database.Listener
}

func newResultFunction(t *testing.T) resultFunction {
	t.Helper()
	e := newEnv(t)
	release := e.deploy().Releases[0]
	host := dbtest.NewHost(t, e.pool, 4000, 1<<32)
	f := resultFunction{
		env: e, host: compute.HostID(host),
		workspace: dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'"),
		workload:  dbtest.One[uuid.UUID](t, e.pool, "select workload_id from releases where id = $1", release.Id),
		container: dbtest.One[uuid.UUID](t, e.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
select w.id, r.id, r.workload_id, 'ready', $2, now(), 1, 1000, 1 << 28 from releases r, workspaces w
where r.id = $1 and w.name = 'acme' returning id`, release.Id, host),
		claims: database.NewListener(e.pool, slog.New(slog.DiscardHandler), database.ChannelClaim),
	}
	var running sync.WaitGroup
	t.Cleanup(running.Wait)
	running.Go(func() { _ = e.edge.Run(t.Context()) })
	return f
}

// finish runs the function's one queued task, which returns returned.
func (f resultFunction) finish() {
	f.t.Helper()
	container := execution.ContainerID(f.container)
	claimed := testkit.Await(f.t, "the function's container claims the queued task", func() ([]execution.ClaimedTask, bool) {
		claimed, err := f.execution.ClaimTasks(f.t.Context(), f.claims, f.host, container, 1, 0)
		if err != nil {
			f.t.Fatal(err)
		}
		return claimed, len(claimed) == 1
	})
	if err := f.execution.CompleteAttempts(f.t.Context(), f.host, []execution.Completion{{Container: container, Outcome: execution.AttemptOutcome{
		Attempt: claimed[0].Attempt, State: execution.AttemptSucceeded,
		Result: &execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(returned)},
	}}})[0]; err != nil {
		f.t.Fatal(err)
	}
}

// finished submits a task of the function and runs it.
func (f resultFunction) finished() uuid.UUID {
	f.t.Helper()
	var submitted apitypes.SubmitTasksResponse
	if status := f.do("POST", functionPath+"/tasks", f.owner, apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{functionInput()}}, &submitted); status != http.StatusCreated {
		f.t.Fatalf("submit answered %d", status)
	}
	f.finish()
	return submitted.Tasks[0].Id
}

func functionInput() apitypes.TaskInput {
	arguments := json.RawMessage(`{"args": [], "kwargs": {}}`)
	return apitypes.TaskInput{Encoding: apitypes.TaskInputEncodingJson, Value: &arguments}
}

// answered sends the owner's request and returns what its 200 carried.
func (f resultFunction) answered(method, path string, body any) []byte {
	resp, err := f.send(method, path, f.owner, body, nil)
	if err != nil {
		f.t.Error(err)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		f.t.Errorf("%s %s answered %d: %v", method, path, resp.StatusCode, err)
	}
	return data
}

// answeredOnceRun posts a request that admits a task and holds for it, runs
// the task, and returns what the request was answered.
func (f resultFunction) answeredOnceRun(path string, body any) []byte {
	f.t.Helper()
	answer := make(chan []byte, 1)
	go func() { answer <- f.answered("POST", path, body) }()
	f.finish()
	return <-answer
}

// A result leaves the platform by whichever API operation hands it to the
// caller, as it does in the answer at the function's URL. Each counts the
// part of its answer that carries the result: the task records and lines
// around it are the platform's own.
func TestAFunctionsResultSentToACallerIsBilledAsItsEgress(t *testing.T) {
	t.Parallel()
	f := newResultFunction(t)
	var want int64
	for _, door := range []struct {
		name string
		// carried reads the result and returns the bytes that carried it.
		carried func() []byte
	}{
		{"a task's result", func() []byte {
			return f.answered("GET", "/v1/workspaces/acme/tasks/"+f.finished().String()+"/result", nil)
		}},
		{"a wait for tasks", func() []byte {
			body := f.answered("POST", "/v1/workspaces/acme/tasks/wait", apitypes.WaitTasksRequest{TaskIds: []uuid.UUID{f.finished(), uuid.New()}})
			var waited struct {
				Tasks []json.RawMessage `json:"tasks"`
			}
			if err := json.Unmarshal(body, &waited); err != nil || len(waited.Tasks) != 1 {
				t.Fatalf("the wait answered %q: %v", body, err)
			}
			return waited.Tasks[0]
		}},
		{"an invocation", func() []byte {
			return f.answeredOnceRun(functionPath+"/invoke", json.RawMessage(`{}`))
		}},
		{"a run's stream", func() []byte {
			lines := bytes.SplitAfter(f.answeredOnceRun(functionPath+"/run", apitypes.RunTaskRequest{Input: functionInput()}), []byte("\n"))
			if len(lines) < 2 {
				t.Fatalf("the run streamed %q", lines)
			}
			return lines[len(lines)-2]
		}},
	} {
		carried := door.carried()
		if !bytes.Contains(carried, []byte(returned)) {
			t.Fatalf("%s gave the caller %d bytes without the result", door.name, len(carried))
		}
		want += int64(len(carried))
		if billed := f.awaitEgress(door.name+" is billed", f.workspace, f.workload, want); billed != want {
			t.Fatalf("after %s the function is billed %d bytes of egress; want %d, the %d bytes that carried its result added",
				door.name, billed, want, len(carried))
		}
	}
}

// A container's calls reach the API over its host's link, so a result it
// fetches never leaves the platform.
func TestAResultAContainerFetchesIsNotEgress(t *testing.T) {
	t.Parallel()
	f := newResultFunction(t)
	task := f.finished()
	inside := api.WithContainer(t.Context(), identity.ContainerPrincipal{
		Container: f.container, Workspace: identity.Workspace{ID: identity.WorkspaceID(f.workspace), Name: "acme", State: identity.WorkspaceActive},
	})
	wait, err := json.Marshal(apitypes.WaitTasksRequest{TaskIds: []uuid.UUID{task}})
	if err != nil {
		t.Fatal(err)
	}
	for _, fetch := range []*http.Request{
		httptest.NewRequestWithContext(inside, "GET", "/v1/workspaces/acme/tasks/"+task.String()+"/result", nil),
		httptest.NewRequestWithContext(inside, "POST", "/v1/workspaces/acme/tasks/wait", bytes.NewReader(wait)),
	} {
		fetch.Header.Set("Content-Type", "application/json")
		fetched := httptest.NewRecorder()
		f.containerAPI.ServeHTTP(fetched, fetch)
		if fetched.Code != http.StatusOK || !bytes.Contains(fetched.Body.Bytes(), []byte(returned)) {
			t.Fatalf("the container's %s %s answered %d with %d bytes; want 200 with the result", fetch.Method, fetch.URL.Path, fetched.Code, fetched.Body.Len())
		}
	}
	// A billed fetch of the container's would be written no later than
	// this one from outside.
	outside := int64(len(f.answered("GET", "/v1/workspaces/acme/tasks/"+task.String()+"/result", nil)))
	if billed := f.awaitEgress("the caller's fetch is billed", f.workspace, f.workload, outside); billed != outside {
		t.Fatalf("the function is billed %d bytes of egress; want the %d a caller outside the platform was sent and none of what its container fetched", billed, outside)
	}
}
