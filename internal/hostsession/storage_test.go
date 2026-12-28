package hostsession_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestStartSendsAWorkspaceGrantFirst(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"},
		"resources": {"cpu_millis": 1000, "memory_mib": 256, "disk_mib": 2048},
		"volumes": [{"name": "data", "mount_path": "/volumes/models", "read_only": true}]}`)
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
	if at := strings.TrimPrefix(grant.GetEndpoint(), "http://"); !slices.Contains(start.GetStorageEndpoints(), at) {
		t.Fatalf("the start names storage at %v, want the grant's %s among them", start.GetStorageEndpoints(), at)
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
}

func TestUnacknowledgedGrantsAreSentAgain(t *testing.T) {
	t.Parallel()
	h := start(t, func(c *hostsession.Config) { c.GrantAckWait = time.Millisecond })
	host, ctx := h.enroll()
	_, container := h.startingWith(host, `{"runtime": "python", "handler": "a:b", "image": {"python_version": "3.12"},
		"volumes": [{"name": "data", "mount_path": "/volumes/data"}]}`)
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

func TestContainerStorageCallsActForTheirTask(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingContainer(host)
	running := h.runningTask(ctx, ws, container).String()
	asTask := map[string]string{hostproto.TaskHeader: running}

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

	reply, err := call(ctx, h.client, container, "POST", "/v1/workspaces/ws/apps/reports/workloads/function/summarize/tasks",
		[]byte(`{"inputs": [{"value": {"args": [1]}}]}`), asTask)
	if err != nil || reply.status != 201 {
		t.Fatalf("spawn: %d %s %v", reply.status, reply.body, err)
	}
	var spawned struct {
		Tasks []struct {
			ParentTaskID string `json:"parent_task_id"`
			RootTaskID   string `json:"root_task_id"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(reply.body, &spawned); err != nil {
		t.Fatal(err)
	}
	if len(spawned.Tasks) != 1 || spawned.Tasks[0].ParentTaskID != running || spawned.Tasks[0].RootTaskID != running {
		t.Fatalf("spawned task lineage %+v, want parent and root %s", spawned.Tasks, running)
	}
}

func TestDiskLeaseOverTheHostConnection(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	_, container := h.startingWith(host, `{"runtime": "python", "handler": "a:b", "image": {"python_version": "3.12"},
		"disks": [{"name": "root", "size_bytes": 1073741824, "mount_path": "/data"}]}`)

	lease, err := h.client.AcquireDisk(ctx, &hostproto.AcquireDiskRequest{ContainerId: container.String(), Name: "root"})
	if err != nil || lease.GetSizeBytes() != 1<<30 || len(lease.GetLeaseToken()) != 32 {
		t.Fatalf("acquire: %v err=%v", lease, err)
	}
	second := dbtest.One[uuid.UUID](t, h.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select workspace_id, release_id, workload_id, 'starting', host_id, slots, cpu_millis, memory_bytes, now() from containers where id = $1
returning id`, container)
	if _, err := h.client.AcquireDisk(ctx, &hostproto.AcquireDiskRequest{ContainerId: second.String(), Name: "root"}); status.Code(err) != codes.Aborted {
		t.Fatalf("acquire a held disk: %v; want aborted so the host retries", err)
	}
	if !dbtest.One[bool](t, h.pool, "select disk_wait_at is not null from containers where id = $1", second) {
		t.Fatal("a container refused a held disk is not recorded as waiting for it")
	}
	dbtest.Exec(t, h.pool, "update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1", second)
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
	const lost = "disk root stopped being served; what reached it is saved"
	if _, err := h.client.ReleaseDisk(ctx, &hostproto.ReleaseDiskRequest{ContainerId: container.String(), DiskId: lease.GetDiskId(), LeaseToken: lease.GetLeaseToken(), Lost: lost}); err != nil {
		t.Fatal(err)
	}
	if got := dbtest.One[string](t, h.pool, "select failed_operation || ': ' || failure_message from disks where id = $1", lease.GetDiskId()); got != "release: "+lost {
		t.Fatalf("a release that lost writes recorded %q", got)
	}

	pastPlan, limited := h.startingWith(host, `{"runtime": "python", "handler": "a:b", "image": {"python_version": "3.12"},
		"disks": [{"name": "root", "size_bytes": 1073741824, "mount_path": "/data"}]}`)
	dbtest.Exec(t, h.pool, `
with owner as (select user_id from workspace_members where workspace_id = $1 and role = 'owner'),
     account as (update billing_accounts set complimentary_since = null where user_id in (select user_id from owner))
update billing_balances set balance_nanos = 1000000000 where user_id in (select user_id from owner)`, uuid.UUID(pastPlan))
	_, err = h.client.AcquireDisk(ctx, &hostproto.AcquireDiskRequest{ContainerId: limited.String(), Name: "root"})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "plan") {
		t.Fatalf("acquire past the plan: %v", err)
	}
}
