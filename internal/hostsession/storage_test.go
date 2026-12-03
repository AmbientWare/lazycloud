package hostsession_test

import (
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestStartSendsAWorkspaceGrantFirst(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingWith(host, `{"handler": "reports:summarize", "image": {"python_version": "3.12"},
		"resources": {"cpu_millis": 1000, "memory_mib": 256, "disk_mib": 2048},
		"volumes": [{"name": "data", "mount_path": "models", "read_only": true}]}`)
	stream := open(t, ctx, h.client)

	grant := receive(t, stream).GetStorageGrant()
	if grant.GetWorkspaceId() != ws.String() || grant.GetAccessKeyId() == "" || grant.GetBucket() == "" {
		t.Fatalf("first command %v, want the workspace's storage grant", grant)
	}
	start := receive(t, stream).GetStart()
	if start.GetContainerId() != container.String() || len(start.GetVolumes()) != 1 || start.GetResources().GetDiskLimitBytes() != 2048<<20 {
		t.Fatalf("start %v", start)
	}
	mount := start.GetVolumes()[0]
	volume := mount.GetVolume()
	if mount.GetMountPath() != "/volumes/models" || !mount.GetReadOnly() || volume.GetPrefix() != "volumes/"+volume.GetVolumeId()+"/" {
		t.Fatalf("volume mount %v", mount)
	}

	client := s3.New(s3.Options{
		Region: grant.GetRegion(), BaseEndpoint: aws.String(grant.GetEndpoint()), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(grant.GetAccessKeyId(), grant.GetSecretAccessKey(), grant.GetSessionToken()),
	})
	if _, err := client.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(grant.GetBucket()), Key: aws.String(volume.GetPrefix() + "x"), Body: strings.NewReader("x"),
	}); err != nil {
		t.Fatalf("write with the grant: %v", err)
	}
	if err := h.store.DeleteVolume(t.Context(), ws, "data"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("delete of a mounted volume: %v", err)
	}
}

func TestStorageRefusalsFailOnlyTheirContainer(t *testing.T) {
	t.Parallel()
	cfg := storagetest.Config(t)
	cfg.Workspaces = storage.WorkspaceBuckets{}
	h := serveWith(t, dbtest.New(t), cfg)
	host, ctx := h.enroll()
	_, volume := h.startingWith(host, `{"handler": "a:b", "image": {"python_version": "3.12"},
		"volumes": [{"name": "data", "mount_path": "data"}]}`)
	_, disk := h.startingWith(host, `{"handler": "a:b", "image": {"python_version": "3.12"},
		"disks": [{"name": "root", "size_bytes": 1073741824, "mount_path": "/data"}]}`)
	_, plain := h.startingWith(host, `{"handler": "a:b", "image": {"python_version": "3.12"}}`)
	stream := open(t, ctx, h.client)

	for {
		msg := receive(t, stream)
		if id := msg.GetStart().GetContainerId(); id == volume.String() || id == disk.String() {
			t.Fatalf("sent the start of %s, whose storage is unavailable", id)
		}
		if msg.GetStart().GetContainerId() == plain.String() {
			break
		}
	}
	for container, want := range map[uuid.UUID]string{
		volume: "storage grant unavailable: workspace buckets are not configured",
		disk:   "storage grant unavailable: workspace buckets are not configured",
	} {
		var state, reason, message string
		if err := h.pool.QueryRow(t.Context(), `select state, coalesce(stop_reason, ''), coalesce(exit_message, '')
from containers where id = $1`, container).Scan(&state, &reason, &message); err != nil {
			t.Fatal(err)
		}
		if state != "stopped" || reason != "start_failed" || message != want {
			t.Errorf("container %s %s/%s %q, want start_failed %q", container, state, reason, message, want)
		}
	}
}

func TestUnacknowledgedGrantsAreSentAgain(t *testing.T) {
	t.Parallel()
	h := start(t, func(c *hostsession.Config) { c.GrantAckWait = time.Millisecond })
	host, ctx := h.enroll()
	_, container := h.startingWith(host, `{"handler": "a:b", "image": {"python_version": "3.12"},
		"volumes": [{"name": "data", "mount_path": "data"}]}`)
	stream := open(t, ctx, h.client)
	first := receive(t, stream)
	if first.GetStorageGrant() == nil {
		t.Fatalf("first command %v, want a storage grant", first)
	}
	if receive(t, stream).GetStart() == nil {
		t.Fatal("the start did not follow the grant")
	}
	again := receive(t, stream)
	if again.GetCommandId() != first.GetCommandId() {
		t.Fatalf("next command %v, want the unacknowledged grant again", again)
	}
	if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Ack{Ack: &hostproto.Ack{CommandId: again.GetCommandId()}}}); err != nil {
		t.Fatal(err)
	}
	// A session applies its host's messages in order, so the report that
	// follows the acknowledgement shows when both are applied.
	reportReady(t, stream, execution.ContainerID(container))
	testkit.Eventually(t, "the session applies the report after the acknowledgement", func() bool {
		return dbtest.One[string](t, h.pool, "select state from containers where id = $1", container) == "ready"
	})
	another := func() string {
		return dbtest.One[uuid.UUID](t, h.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
			select workspace_id, release_id, workload_id, 'starting', host_id, 1, 1000, 1 << 28, now() from containers where id = $1 returning id`, container).String()
	}
	// Grants sent before the acknowledgement was applied precede the start
	// of a container added after it.
	for added := another(); receive(t, stream).GetStart().GetContainerId() != added; {
	}
	next := another()
	if msg := receive(t, stream); msg.GetStart().GetContainerId() != next {
		t.Fatalf("sent %s after the host acknowledged its grant, want the next start", msg.GetCommandId())
	}
}

func TestCloudBucketKeysComeFromWorkspaceSecrets(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	spec := `{"handler": "reports:summarize", "image": {"python_version": "3.12"},
		"volumes": [{"name": "models", "mount_path": "/models", "read_only": true,
		  "cloud_bucket": {"bucket": "user-models", "prefix": "v1/", "region": "us-east-2",
		    "access_key_secret": "AWS_KEY", "secret_key_secret": "AWS_SECRET"}}]}`
	ws, container := h.startingWith(host, spec)
	if _, err := h.secrets.Create(t.Context(), ws, "AWS_KEY", "AKIAEXAMPLE"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.secrets.Create(t.Context(), ws, "AWS_SECRET", "secret-value"); err != nil {
		t.Fatal(err)
	}
	stream := open(t, ctx, h.client)
	start := receive(t, stream).GetStart()
	bucket := start.GetVolumes()[0].GetCloudBucket()
	if start.GetContainerId() != container.String() || bucket.GetBucket() != "user-models" || bucket.GetPrefix() != "v1/" ||
		bucket.GetAccessKeyId() != "AKIAEXAMPLE" || bucket.GetSecretAccessKey() != "secret-value" || !start.GetVolumes()[0].GetReadOnly() {
		t.Fatalf("start %v", start)
	}
}

func TestContainerStorageCallsActForTheirTask(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingContainer(host)
	running := h.runningTask(ctx, ws, container).String()
	asTask := map[string]string{hostproto.TaskHeader: running}

	reply, err := call(ctx, h.client, container, "POST", "/v1/workspaces/ws/queues/jobs/messages", []byte(`{"messages": ["IjEi"]}`), asTask)
	if err != nil || reply.status != 204 {
		t.Fatalf("queue put: %d %s %v", reply.status, reply.body, err)
	}
	reply, err = call(ctx, h.client, container, "POST", "/v1/workspaces/ws/queues/jobs/pop", nil, nil)
	if err != nil || reply.status != 200 || !strings.Contains(string(reply.body), "IjEi") {
		t.Fatalf("queue pop: %d %s %v", reply.status, reply.body, err)
	}
	reply, err = call(ctx, h.client, container, "PUT", "/v1/workspaces/ws/maps/cache/entries/k", []byte(`{"value": "MQ=="}`), nil)
	if err != nil || reply.status != 200 {
		t.Fatalf("map set: %d %s %v", reply.status, reply.body, err)
	}

	artifact := func(task string, headers map[string]string) int {
		body := []byte(`{"task_id": "` + task + `", "filename": "out.txt", "size_bytes": 1}`)
		reply, err := call(ctx, h.client, container, "POST", "/v1/workspaces/ws/artifacts", body, headers)
		if err != nil {
			t.Fatal(err)
		}
		return reply.status
	}
	if status := artifact(running, asTask); status != 201 {
		t.Fatalf("artifact for the running task: %d", status)
	}
	if status := artifact(uuid.NewString(), asTask); status != 403 {
		t.Fatalf("artifact naming another task: %d", status)
	}
	if status := artifact(running, nil); status != 403 {
		t.Fatalf("artifact without the calling task: %d", status)
	}
}

func TestDiskLeaseOverTheHostConnection(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	_, container := h.startingWith(host, `{"handler": "a:b", "image": {"python_version": "3.12"},
		"disks": [{"name": "root", "size_bytes": 1073741824, "mount_path": "/data"}]}`)

	lease, err := h.client.AcquireDisk(ctx, &hostproto.AcquireDiskRequest{ContainerId: container.String(), Name: "root"})
	if err != nil || lease.GetSizeBytes() != 1<<30 || len(lease.GetLeaseToken()) != 32 {
		t.Fatalf("acquire: %v err=%v", lease, err)
	}
	if _, err := h.client.AcquireDisk(ctx, &hostproto.AcquireDiskRequest{ContainerId: container.String(), Name: "other"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("undeclared disk: %v", err)
	}
	record := &hostproto.RecordDiskGenerationRequest{
		ContainerId: container.String(), DiskId: lease.GetDiskId(), LeaseToken: lease.GetLeaseToken(),
		Generation: &hostproto.DiskGeneration{Generation: 1, IndexSha256: strings.Repeat("a", 64)},
	}
	if _, err := h.client.RecordDiskGeneration(ctx, record); err != nil {
		t.Fatal(err)
	}
	record.Generation.Generation = 3
	if _, err := h.client.RecordDiskGeneration(ctx, record); status.Code(err) != codes.Aborted {
		t.Fatalf("out-of-order generation: %v", err)
	}
	if _, err := h.client.ReleaseDisk(ctx, &hostproto.ReleaseDiskRequest{ContainerId: container.String(), DiskId: lease.GetDiskId(), LeaseToken: []byte("x")}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("release with a forged token: %v", err)
	}
	if _, err := h.client.ReleaseDisk(ctx, &hostproto.ReleaseDiskRequest{ContainerId: container.String(), DiskId: lease.GetDiskId(), LeaseToken: lease.GetLeaseToken()}); err != nil {
		t.Fatal(err)
	}
}

func TestDiskPlanRefusalReachesTheHost(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingWith(host, `{"handler": "a:b", "image": {"python_version": "3.12"},
		"disks": [{"name": "root", "size_bytes": 1073741824, "mount_path": "/data"}]}`)
	if _, err := h.pool.Exec(t.Context(), `
with owner as (select user_id from workspace_members where workspace_id = $1 and role = 'owner'),
     account as (update billing_accounts set complimentary_since = null where user_id in (select user_id from owner))
update billing_balances set balance_nanos = 1000000000 where user_id in (select user_id from owner)`, uuid.UUID(ws)); err != nil {
		t.Fatal(err)
	}

	_, err := h.client.AcquireDisk(ctx, &hostproto.AcquireDiskRequest{ContainerId: container.String(), Name: "root"})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "more than its plan allows (0 GiB)") {
		t.Fatalf("acquire past the plan: %v", err)
	}
}
