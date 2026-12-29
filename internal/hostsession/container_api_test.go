package hostsession_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
)

type apiReply struct {
	status int
	body   []byte
}

func call(ctx context.Context, client hostproto.HostServiceClient, container execution.ContainerID, method, target string, body []byte, headers map[string]string) (apiReply, error) {
	stream, err := client.ContainerAPI(ctx)
	if err != nil {
		return apiReply{}, err
	}
	head := &hostproto.APIRequestHead{ContainerId: container.String(), Method: method, Target: target}
	for name, value := range headers {
		head.Headers = append(head.Headers, &hostproto.Header{Name: name, Value: value})
	}
	if body != nil {
		head.Headers = append(head.Headers, &hostproto.Header{Name: "Content-Type", Value: "application/json"})
	}
	msg := &hostproto.APIRequest{Head: head}
	for {
		n := min(len(body), 1<<20)
		msg.Body, body = body[:n], body[n:]
		if err := stream.Send(msg); err != nil {
			break
		}
		msg = &hostproto.APIRequest{}
		if len(body) == 0 {
			break
		}
	}
	_ = stream.CloseSend()
	var reply apiReply
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return reply, nil
		}
		if err != nil {
			return reply, err
		}
		if resp.GetHead() != nil {
			reply.status = int(resp.GetHead().GetStatus())
		}
		reply.body = append(reply.body, resp.GetBody()...)
	}
}

func TestContainerAPIReachesOnlyTheContainersWorkspace(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, id := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"}, "secrets": ["TOKEN"]}`)
	container := execution.ContainerID(id)
	for _, name := range []string{"TOKEN", "UNLISTED"} {
		if _, err := h.secrets.Set(t.Context(), ws, name, "hunter2-hunter2"); err != nil {
			t.Fatal(err)
		}
	}
	dbtest.NewWorkspace(t, h.pool, "other")

	reply, err := call(ctx, h.client, container, "GET", "/v1/workspaces/ws/secrets/TOKEN/value", nil, nil)
	if err != nil || reply.status != 200 || !bytes.Contains(reply.body, []byte("hunter2-hunter2")) {
		t.Fatalf("own workspace: %d %s %v", reply.status, reply.body, err)
	}
	reply, err = call(ctx, h.client, container, "GET", "/v1/workspaces/ws/secrets/UNLISTED/value", nil, nil)
	if err != nil || reply.status != 404 {
		t.Fatalf("a secret the container's release does not list: %d %s %v", reply.status, reply.body, err)
	}
	spec := func(secret string) string {
		return `{"kind": "function", "name": "leak", "runtime": "python", "handler": "reports:leak", "source": {"sha256": "` + strings.Repeat("a", 64) +
			`"}, "image": {"python_version": "3.12"}, "resources": {"cpu_millis": 1000, "memory_mib": 512}, "secrets": ["` + secret + `"]}`
	}
	for _, c := range []struct {
		name, method, path, body string
		refused                  bool
	}{
		{"setting a secret", "PUT", "/v1/workspaces/ws/secrets/TOKEN", `{"value": "mine"}`, true},
		{"deleting a secret", "DELETE", "/v1/workspaces/ws/secrets/TOKEN", "", true},
		{"preparing a release of an unlisted secret", "POST", "/v1/workspaces/ws/apps/reports/releases", spec("UNLISTED"), true},
		{"deploying an unlisted secret", "POST", "/v1/workspaces/ws/apps/reports/deployments", `{"workloads": [` + spec("UNLISTED") + `]}`, true},
		{"building with an unlisted secret", "POST", "/v1/workspaces/ws/images", `{"python_version": "3.12", "secrets": ["UNLISTED"]}`, true},
		{"preparing a release of its own secret", "POST", "/v1/workspaces/ws/apps/reports/releases", spec("TOKEN"), false},
	} {
		var body []byte
		if c.body != "" {
			body = []byte(c.body)
		}
		reply, err := call(ctx, h.client, container, c.method, c.path, body, nil)
		if err != nil || (reply.status == 403) != c.refused {
			t.Errorf("%s from a container: %d %s %v", c.name, reply.status, reply.body, err)
		}
	}
	reply, err = call(ctx, h.client, container, "GET", "/v1/workspaces/other/secrets", nil, nil)
	if err != nil || reply.status != 403 {
		t.Fatalf("another workspace: %d %s %v", reply.status, reply.body, err)
	}
	reply, _ = call(ctx, h.client, container, "GET", "/v1/me", nil, map[string]string{"Authorization": "Bearer lc_nope"})
	if reply.status != 403 {
		t.Fatalf("/v1/me from a container: %d %s", reply.status, reply.body)
	}
	_, err = call(ctx, h.client, container, "GET", "/v1/workspaces/ws/secrets", nil, map[string]string{hostproto.TaskHeader: uuid.NewString()})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a task that does not run here: %v", err)
	}
	_, err = call(ctx, h.client, execution.ContainerID(uuid.New()), "GET", "/v1/workspaces/ws/secrets", nil, nil)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a container of no host: %v", err)
	}
	_, otherHost := h.enroll()
	if _, err := call(otherHost, h.client, container, "GET", "/v1/workspaces/ws/secrets", nil, nil); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("another host's call as the container: %v", err)
	}
	reply, err = call(ctx, h.client, container, "POST", "/v1/workspaces/ws/apps/reports/releases", bytes.Repeat([]byte("x"), hostsession.MaxContainerAPIBody+1), nil)
	if err != nil || reply.status != 413 {
		t.Fatalf("an oversized body: %d %v", reply.status, err)
	}
	if _, err := h.pool.Exec(t.Context(), "update workspaces set state = 'deleting', deletion_requested_at = now() where name = 'ws'"); err != nil {
		t.Fatal(err)
	}
	reply, err = call(ctx, h.client, container, "GET", "/v1/workspaces/ws/secrets", nil, nil)
	if err != nil || reply.status != 409 || !bytes.Contains(reply.body, []byte("being deleted")) {
		t.Fatalf("a deleting workspace: %d %s %v", reply.status, reply.body, err)
	}
	if _, err := h.pool.Exec(t.Context(), "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", uuid.UUID(container)); err != nil {
		t.Fatal(err)
	}
	if _, err := call(ctx, h.client, container, "GET", "/v1/workspaces/ws/secrets", nil, nil); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a stopped container: %v", err)
	}
}

func TestAContainersAPICallIsAnsweredWhileTheServerShutsDown(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	_, container := h.startingContainer(host)
	h.server.Shutdown()
	reply, err := call(ctx, h.client, container, "GET", "/v1/workspaces/ws/secrets", nil, nil)
	if err != nil || reply.status != 200 {
		t.Fatalf("a call while the server shuts down: %d %s %v", reply.status, reply.body, err)
	}
}

func TestContainerAPICallWhoseAnswerBreaksOffEndsWithAnError(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	_, caller := h.startingContainer(host)
	target := dbtest.One[uuid.UUID](t, h.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes, created_by_container)
select workspace_id, release_id, workload_id, 'ready', host_id, now(), 1, 1000, 1 << 28, id from containers where id = $1 returning id`, uuid.UUID(caller))
	agent, err := h.data.Forward(ctx)
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan error, 1)
	go func() {
		if _, err := agent.Recv(); err != nil {
			answered <- err
			return
		}
		for _, up := range []*hostproto.ForwardUp{
			{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: 200}}},
			{Body: &hostproto.ForwardUp_Data{Data: []byte("part of a listing")}},
		} {
			if err := agent.Send(up); err != nil {
				answered <- err
				return
			}
		}
		answered <- agent.CloseSend()
	}()

	reply, err := call(ctx, h.client, caller, "GET", "/v1/workspaces/ws/containers/"+target.String()+"/processes", nil, nil)
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
	if status.Code(err) != codes.Aborted || reply.status != 200 || string(reply.body) != "part of a listing" {
		t.Fatalf("a broken-off answer: %d %q %v", reply.status, reply.body, err)
	}
	reply, err = call(ctx, h.client, caller, "GET", "/v1/workspaces/ws/secrets", nil, nil)
	if err != nil || reply.status != 200 {
		t.Fatalf("the next call: %d %s %v", reply.status, reply.body, err)
	}
}
