package api_test

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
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
		billed := testkit.Await(t, c.name+" is billed", func() (int64, bool) {
			billed := dbtest.One[int64](t, e.pool, `
select coalesce(sum(q.bytes), 0)::bigint from egress_quarters q join workloads w on w.id = q.workload_id and w.app_id = q.app_id
where q.workload_id = $1 and q.workspace_id = $2`, c.workload, workspace)
			return billed, billed >= want[c.workload]
		})
		if billed != want[c.workload] {
			t.Fatalf("after %s its workload is billed %d bytes of egress; want %d, the %d bytes of each thing sent to a caller outside the platform",
				c.name, billed, want[c.workload], relayed)
		}
	}
}
