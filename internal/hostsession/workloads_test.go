package hostsession_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestContainersCannotControlWorkloadsTheyDidNotStart(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	_, container := h.startingContainer(host)
	var other uuid.UUID
	if err := h.pool.QueryRow(t.Context(), `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, purpose)
select workspace_id, release_id, (select workload_id from releases where id = release_id), 'ready', host_id, 1, 1000, 1 << 28, now(), 'instance' from containers where id = $1 returning id`,
		uuid.UUID(container)).Scan(&other); err != nil {
		t.Fatal(err)
	}
	refused := []struct{ method, target string }{
		{"PUT", "/v1/workspaces/ws/containers/" + other.String() + "/network"},
		{"PUT", "/v1/workspaces/ws/containers/" + other.String() + "/keep-warm"},
		{"POST", "/v1/workspaces/ws/containers/" + other.String() + "/snapshots"},
		{"DELETE", "/v1/workspaces/ws/memory-snapshots/" + uuid.NewString()},
		{"POST", "/v1/workspaces/ws/containers/" + other.String() + "/filesystem-images"},
		{"GET", "/v1/workspaces/ws/containers/" + other.String() + "/processes"},
		{"POST", "/v1/workspaces/ws/containers/" + other.String() + "/stop"},
		{"POST", "/v1/workspaces/ws/ssh/certificates"},
		{"GET", "/v1/workspaces/ws/ssh/hosts"},
	}
	bodies := map[string][]byte{
		"network": []byte(`{"block_network": false, "allow_list": []}`), "keep-warm": []byte(`{"keep_warm_seconds": 60}`),
		"certificates": []byte(`{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIC8acQNNRzh90eTcyMlzscI+Ptp/zWkhxkBBzlbQQ3ES"}`),
	}
	for _, r := range refused {
		var body []byte
		for suffix, b := range bodies {
			if strings.HasSuffix(r.target, suffix) {
				body = b
			}
		}
		reply, err := call(ctx, h.client, container, r.method, r.target, body, nil)
		if err != nil || reply.status != 403 {
			t.Errorf("%s %s from a function container: %d %s %v", r.method, r.target, reply.status, reply.body, err)
		}
	}
	reply, err := call(ctx, h.client, execution.ContainerID(other), "GET", "/v1/workspaces/ws/secrets", nil, nil)
	if err != nil || reply.status != 403 {
		t.Fatalf("secrets from an instance: %d %s %v", reply.status, reply.body, err)
	}
}

func TestFilesystemImagesMustLandInTheWorkspaceRepository(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingContainer(host)
	if _, err := h.pool.Exec(t.Context(), "update containers set state = 'ready', ready_at = now()"); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	for _, c := range []struct {
		reference string
		published bool
	}{
		{"docker.io/library/busybox@sha256:" + digest, false},
		{"127.0.0.1:1/lazycloud/filesystems/" + uuid.UUID(ws).String() + "@sha256:" + digest, true},
	} {
		request, err := h.execution.CreateFilesystemImage(t.Context(), execution.CallerUser, ws, container)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.client.CompleteFilesystemImage(ctx, &hostproto.CompleteFilesystemImageRequest{
			ContainerId: container.String(), RequestId: request.String(), Reference: c.reference, Architecture: "amd64",
		}); err != nil {
			t.Fatal(err)
		}
		image, err := h.execution.WaitFilesystemImage(t.Context(), h.listener, ws, request, testkit.WaitLimit)
		if err != nil {
			t.Fatal(err)
		}
		if (image.State == apitypes.FilesystemImageStatePublished) != c.published || (image.ImageID != nil) != c.published || (image.Failure == nil) != c.published {
			t.Fatalf("%s: %+v", c.reference, image)
		}
		if _, err := h.execution.WaitFilesystemImage(t.Context(), h.listener, identity.WorkspaceID(uuid.New()), request, 0); !errors.Is(err, execution.ErrNotFound) {
			t.Fatalf("another workspace read the image: %v", err)
		}
	}
}

func TestNetworkChangesWaitForTheHost(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingContainer(host)
	if _, err := h.pool.Exec(t.Context(), "update containers set state = 'ready', ready_at = now()"); err != nil {
		t.Fatal(err)
	}
	stream := open(t, ctx, h.client, &hostproto.ContainerReport{
		ContainerId: container.String(), Phase: hostproto.ContainerPhase_CONTAINER_PHASE_READY, ObservedAt: timestamppb.Now(),
	})
	for _, c := range []struct {
		failure string
		applied bool
	}{{"", true}, {"nft: the helper exited with code 1", false}} {
		marker := dbtest.One[uuid.UUID](t, h.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
			select workspace_id, release_id, workload_id, 'starting', host_id, 1, 1000, 1 << 28, now() from containers where id = $1 returning id`, uuid.UUID(container))
		done := make(chan error, 1)
		go func() {
			_, err := h.execution.SetNetwork(t.Context(), h.listener, execution.CallerUser, ws, container, execution.NetworkPolicy{Block: true, Allow: []string{}})
			done <- err
		}()
		var update *hostproto.UpdateNetwork
		for update == nil {
			update = receive(t, stream).GetNetwork()
		}
		if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Container{Container: &hostproto.ContainerReport{
			ContainerId: container.String(), Phase: hostproto.ContainerPhase_CONTAINER_PHASE_READY, ObservedAt: timestamppb.Now(),
			NetworkVersion: update.GetVersion() - 1,
		}}}); err != nil {
			t.Fatal(err)
		}
		// A session applies its host's messages in order, so the marker's
		// report shows when the report of the previous version is applied.
		reportReady(t, stream, execution.ContainerID(marker))
		testkit.Eventually(t, "the session applies the report of the previous version", func() bool {
			return dbtest.One[string](t, h.pool, "select state from containers where id = $1", marker) == "ready"
		})
		select {
		case err := <-done:
			t.Fatalf("the change returned before the host applied it: %v", err)
		default:
		}
		if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Container{Container: &hostproto.ContainerReport{
			ContainerId: container.String(), Phase: hostproto.ContainerPhase_CONTAINER_PHASE_READY, ObservedAt: timestamppb.Now(),
			NetworkVersion: update.GetVersion(), NetworkError: c.failure,
		}}}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if c.applied != (err == nil) || (!c.applied && apitypes.CodeOf(err) != apitypes.Unavailable) {
				t.Fatalf("version %d with failure %q: %v", update.GetVersion(), c.failure, err)
			}
		case <-time.After(testkit.WaitLimit):
			t.Fatal("the change never returned")
		}
	}
}

func TestAPreviewsContainerGetsTheChangesItLacksOnceReady(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	_, container := h.startingContainer(host)
	dbtest.Exec(t, h.pool, `
insert into previews (release_id, workspace_id, user_id, kind, lease_expires_at, changes_sha256)
select c.release_id, c.workspace_id, m.user_id, 'function', now() + interval '1 hour', sha256('new')
from containers c join workspace_members m on m.workspace_id = c.workspace_id where c.id = $1`, uuid.UUID(container))
	digest := func(contents string) string {
		sum := sha256.Sum256([]byte(contents))
		return hex.EncodeToString(sum[:])
	}
	report := func(phase hostproto.ContainerPhase, changes string) *hostproto.ContainerReport {
		return &hostproto.ContainerReport{ContainerId: container.String(), Phase: phase, ObservedAt: timestamppb.Now(), Changes: digest(changes)}
	}
	stream := open(t, ctx, h.client, report(hostproto.ContainerPhase_CONTAINER_PHASE_STARTING, "old"))
	send := func(r *hostproto.ContainerReport) {
		t.Helper()
		if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Container{Container: r}}); err != nil {
			t.Fatal(err)
		}
	}
	send(report(hostproto.ContainerPhase_CONTAINER_PHASE_READY, "old"))
	var update *hostproto.UpdateWorkspace
	for update == nil {
		msg := receive(t, stream)
		if start := msg.GetStart(); start != nil && start.GetChanges().GetSha256() != digest("new") {
			t.Fatalf("the container starts with changes %s, want the preview's", start.GetChanges().GetSha256())
		}
		update = msg.GetWorkspace()
	}
	if update.GetContainerId() != container.String() || update.GetSource().GetSha256() != digest("src") ||
		update.GetChanges().GetSha256() != digest("new") || update.GetRuntime() != "python" {
		t.Fatalf("the container is sent %v, want its source, its preview's changes and its runtime", update)
	}
	send(report(hostproto.ContainerPhase_CONTAINER_PHASE_READY, "new"))
	testkit.Eventually(t, "the changes the host reports are recorded", func() bool {
		return dbtest.One[bool](t, h.pool, "select changes_sha256 = sha256('new') from containers where id = $1", uuid.UUID(container))
	})
}
