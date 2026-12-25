package hostsession_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const managedTemplate = "docker.io/library/python:{version}-slim"

func managedSource(version string) string {
	return "docker.io/library/python@sha256:" + strings.Repeat(version[len(version)-1:], 64)
}

func managedReference(version string) string {
	return "127.0.0.1:1/lazycloud/platform/docker.io/library/python-" + version + "@sha256:" + strings.Repeat("c", 64)
}

func recordManagedSource(t *testing.T, pool *pgxpool.Pool, version string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "insert into managed_images (python_version, template, source) values ($1, $2, $3)",
		version, managedTemplate, managedSource(version)); err != nil {
		t.Fatal(err)
	}
}

func publishManagedImage(t *testing.T, pool *pgxpool.Pool, version string) {
	t.Helper()
	recordManagedSource(t, pool, version)
	convertManagedImage(t, pool, version)
}

func convertManagedImage(t *testing.T, pool *pgxpool.Pool, version string) {
	t.Helper()
	convertImage(t, pool, managedSource(version), managedReference(version))
}

func convertImage(t *testing.T, pool *pgxpool.Pool, reference, mirror string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `
with copy as (
    insert into platform_images (reference, architecture, mirror) values ($1, 'amd64', $2)
    on conflict (reference, architecture) do update set mirror = excluded.mirror, lease_token = null, leased_until = null
), layer as (
    insert into image_layers (id, blob_digest, diff_id, frames)
    values (gen_random_uuid(), 'sha256:' || encode(sha256($3::bytea), 'hex'), 'sha256:' || encode(sha256($3::bytea), 'hex'), 0)
    returning id
), refs as (
    insert into image_reference_layers (reference, position, layer_id) select $2, 0, id from layer
)
select pg_notify('lc_image_build', 'platform-images')`,
		reference, mirror, []byte(mirror))
	if err != nil {
		t.Fatal(err)
	}
}

var document *openapi3.T

func TestMain(m *testing.M) {
	var err error
	if document, err = api.GetSpec(); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

type harness struct {
	t         *testing.T
	pool      *pgxpool.Pool
	client    hostproto.HostServiceClient
	data      hostproto.HostDataClient
	compute   *compute.Compute
	execution *execution.Execution
	secrets   *secrets.Secrets
	obs       *observability.Observability
	listener  *database.Listener
	store     *storage.Storage
}

func start(t *testing.T, configure ...func(*hostsession.Config)) *harness {
	t.Helper()
	return serveWith(t, dbtest.New(t), storagetest.Config(t), configure...)
}

func grantsLasting(d time.Duration) func(*hostsession.Config) {
	return func(c *hostsession.Config) { c.LayerLifetime = d }
}

func serveWith(t *testing.T, pool *pgxpool.Pool, cfg storage.Config, configure ...func(*hostsession.Config)) *harness {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	listener := database.NewListener(pool, logger, append(api.Channels(), database.ChannelHost, database.ChannelPodNames, databases.Channel)...)
	e := execution.NewExecution(pool)
	c := compute.NewCompute(pool, e, compute.Config{})
	store := storage.NewStorage(pool, cfg, c)
	vault := secretstest.New(t, pool)
	podTickets, podTicketSigner, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ident := identity.NewIdentity(pool, identity.Config{})
	edges, err := edge.NewEdge(pool, ident, e, listener, edge.Config{
		URL: "https://lazycloud.test", SessionPool: pool, FailureCheckInterval: edge.FailureCheckInterval, RequestFlush: edge.RequestFlush,
		MissReloadInterval: edge.MissReloadInterval, PodTicketKey: podTicketSigner,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	im, err := images.NewImages(pool, e, vault, store, images.Config{
		Registry: "127.0.0.1:1", Repository: "lazycloud", ManagedBase: managedTemplate, PlatformTransferBackoff: images.PlatformTransferBackoff,
	})
	if err != nil {
		t.Fatal(err)
	}
	containerAPI, err := api.NewContainerHandler(document, api.Owners{
		Identity: ident, Control: control.NewControl(pool), Storage: store, Execution: e, Compute: c, Images: im,
		Secrets: vault, Schedules: schedules.NewSchedules(pool, e), Listener: listener, Edge: edges,
	}, api.Config{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	publishManagedImage(t, pool, "3.12")
	obs := observability.NewObservability(pool, nil, logger)
	config := hostsession.Config{
		PodTicketKey:   podTickets,
		TouchInterval:  100 * time.Millisecond,
		LayerLifetime:  hostsession.LayerLifetime,
		ReplicaRecheck: hostsession.ReplicaRecheck,
		GrantAckWait:   hostsession.GrantAckWait,
		ResizeAckWait:  hostsession.ResizeAckWait,
		Secrets:        vault,
		ContainerAPI:   containerAPI,
		Observability:  obs,
		Databases:      databases.NewDatabases(pool, store, c, e, vault, databases.DefaultConfig()),

		DatabaseNodeHold: hostsession.DatabaseNodeHold,
	}
	for _, c := range configure {
		c(&config)
	}
	srv, err := hostsession.NewServer(c, e, store, im, listener, config, logger)
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer(srv.ServerOptions()...)
	hostproto.RegisterHostServiceServer(g, srv)
	hostproto.RegisterHostDataServer(g, edges.DataServer(hostsession.HostFrom))
	lis := testkit.Listen(t)
	runCtx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = listener.Run(runCtx) })
	wg.Go(func() { _ = obs.RunIngest(runCtx) })
	wg.Go(func() { _ = obs.RunStartedPublisher(runCtx) })
	wg.Go(func() { _ = edges.Run(runCtx) })
	wg.Go(func() { _ = g.Serve(lis) })
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		srv.Shutdown()
		edges.Shutdown()
		g.GracefulStop()
		srv.Wait()
		stop()
		wg.Wait()
	})
	return &harness{
		t: t, pool: pool, client: hostproto.NewHostServiceClient(conn), data: hostproto.NewHostDataClient(conn), compute: c, execution: e, secrets: vault, obs: obs, listener: listener,
		store: store,
	}
}

func (h *harness) enroll() (compute.HostID, context.Context) {
	h.t.Helper()
	join, _, err := h.compute.CreateJoinToken(h.t.Context(), time.Minute)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := h.client.Enroll(h.t.Context(), &hostproto.EnrollRequest{
		JoinToken: join, Hostname: "host-a", Capacity: &hostproto.Capacity{CpuMillis: 4000, MemoryBytes: 8 << 30},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	ctx := metadata.AppendToOutgoingContext(h.t.Context(), "authorization", "Bearer "+resp.GetHostToken())
	return compute.HostID(uuid.MustParse(resp.GetHostId())), ctx
}

func (h *harness) startingContainer(host compute.HostID) (identity.WorkspaceID, execution.ContainerID) {
	h.t.Helper()
	ws, container := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"}, "environment": {"MODE": "test"},
		  "concurrency": 2, "timeout_seconds": 60, "max_pending_tasks": 10}`)
	return ws, execution.ContainerID(container)
}

// startingWith seeds a starting container of an active release with spec on
// host, in a workspace of its own: "ws" for the test's first, numbered after.
func (h *harness) startingWith(host compute.HostID, spec string) (identity.WorkspaceID, uuid.UUID) {
	h.t.Helper()
	ctx := h.t.Context()
	var ws, release, container uuid.UUID
	err := h.pool.QueryRow(ctx, `
with ws as (insert into workspaces (name)
            select 'ws' || case count(*) when 0 then '' else '-' || count(*) end from workspaces returning id),
     app as (insert into apps (workspace_id, name, state) select id, 'reports', 'active' from ws returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'summarize', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, $1::jsonb, sha256('spec'), sha256('src') from wl returning id)
select ws.id, rel.id from ws, rel`, spec).Scan(&ws, &release)
	if err != nil {
		h.t.Fatal(err)
	}
	dbtest.OwnWorkspaces(h.t, h.pool)
	err = h.pool.QueryRow(ctx, `
with wl as (update workloads set active_release_id = $2, next_version = 2
            where id = (select workload_id from releases where id = $2) returning id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select $1, $2, wl.id, 'starting', $3, coalesce(($4::jsonb->>'concurrency')::int, 1), 1000, 1 << 28, now() from wl returning id`,
		ws, release, uuid.UUID(host), spec).Scan(&container)
	if err != nil {
		h.t.Fatal(err)
	}
	return identity.WorkspaceID(ws), container
}

type hostStream = grpc.BidiStreamingClient[hostproto.HostMessage, hostproto.ServerMessage]

func open(t *testing.T, ctx context.Context, client hostproto.HostServiceClient, containers ...*hostproto.ContainerReport) hostStream {
	t.Helper()
	return openHello(t, ctx, client, &hostproto.Hello{BootId: "boot-1", Containers: containers})
}

func openHello(t *testing.T, ctx context.Context, client hostproto.HostServiceClient, hello *hostproto.Hello) hostStream {
	t.Helper()
	stream, err := client.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if hello.Capacity == nil {
		hello.Capacity = &hostproto.Capacity{CpuMillis: 4000, MemoryBytes: 8 << 30}
	}
	if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Hello{Hello: hello}}); err != nil {
		t.Fatal(err)
	}
	return stream
}

func reportReady(t *testing.T, stream hostStream, container execution.ContainerID) {
	t.Helper()
	if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Container{Container: &hostproto.ContainerReport{
		ContainerId: container.String(), Phase: hostproto.ContainerPhase_CONTAINER_PHASE_READY, ObservedAt: timestamppb.Now(),
	}}}); err != nil {
		t.Fatal(err)
	}
}

// runningTask marks the containers ready and returns the one task it
// submits and claims in container.
func (h *harness) runningTask(ctx context.Context, ws identity.WorkspaceID, container execution.ContainerID) execution.TaskID {
	h.t.Helper()
	if _, err := h.pool.Exec(ctx, "update containers set state = 'ready', ready_at = now()"); err != nil {
		h.t.Fatal(err)
	}
	tasks, err := h.execution.Submit(ctx, execution.SubmitRequest{
		Workspace: ws, App: "reports", Function: "summarize",
		Inputs: []execution.TaskInput{{Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(`{"args": []}`)}}},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	claim, err := h.client.ClaimTasks(ctx, &hostproto.ClaimTasksRequest{ContainerId: container.String(), MaxTasks: 1})
	if err != nil || len(claim.GetTasks()) != 1 || claim.GetTasks()[0].GetRootTaskId() != tasks[0].ID.String() {
		h.t.Fatalf("claim %v, %v", claim, err)
	}
	return tasks[0].ID
}

func receive(t *testing.T, stream hostStream) *hostproto.ServerMessage {
	t.Helper()
	got := make(chan *hostproto.ServerMessage, 1)
	failed := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				failed <- err
				return
			}
			if msg.GetInternalNetworks() == nil {
				got <- msg
				return
			}
		}
	}()
	select {
	case msg := <-got:
		return msg
	case err := <-failed:
		t.Fatalf("receive: %v", err)
	case <-time.After(testkit.WaitLimit):
		t.Fatal("timed out waiting for a command")
	}
	return nil
}

func (h *harness) startingPod(host compute.HostID, kind string) uuid.UUID {
	h.t.Helper()
	_, container := h.startingWith(host, `{"name": "box", "image": {"python_version": "3.12"},
		"pod": {"kind": "`+kind+`", "command": ["sleep", "infinity"], "ports": {"http": 8000}}}`)
	dbtest.Exec(h.t, h.pool, "update workloads set kind = $2 where id = (select workload_id from containers where id = $1)", container, kind)
	return container
}

func sessionEnd(t *testing.T, stream hostStream) error {
	t.Helper()
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				ended <- err
				return
			}
		}
	}()
	select {
	case err := <-ended:
		return err
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the session stayed open")
		return nil
	}
}

func TestSessionReconcilesAndResendsAfterReconnect(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"}, "environment": {"MODE": "test"},
		"concurrency": 2, "timeout_seconds": 60, "max_pending_tasks": 10, "secrets": ["TOKEN"],
		"volumes": [{"name": "models", "mount_path": "/models", "read_only": true,
		  "cloud_bucket": {"bucket": "user-models", "prefix": "v1/", "region": "us-east-2",
		    "access_key_secret": "AWS_KEY", "secret_key_secret": "AWS_SECRET"}}]}`)
	for name, value := range map[string]string{"TOKEN": "hunter2-hunter2", "UNNAMED": "not-for-this-start", "AWS_KEY": "AKIAEXAMPLE", "AWS_SECRET": "secret-value"} {
		if _, err := h.secrets.Set(t.Context(), ws, name, value); err != nil {
			t.Fatal(err)
		}
	}
	sandbox, pod := h.startingPod(host, "sandbox"), h.startingPod(host, "pod")
	unknown := uuid.NewString()

	sessionCtx, closeSession := context.WithCancel(ctx)
	stream := open(t, sessionCtx, h.client, &hostproto.ContainerReport{
		ContainerId: unknown, Phase: hostproto.ContainerPhase_CONTAINER_PHASE_READY, ObservedAt: timestamppb.Now(),
	})
	stop := receive(t, stream)
	if stop.GetStop().GetContainerId() != unknown {
		t.Fatalf("first command %v, want a stop for the unknown container", stop)
	}
	starts := func(stream hostStream) map[string]*hostproto.StartContainer {
		got := map[string]*hostproto.StartContainer{}
		for len(got) < 3 {
			if s := receive(t, stream).GetStart(); s != nil {
				got[s.GetContainerId()] = s
			}
		}
		return got
	}
	sent := starts(stream)
	first := sent[container.String()]
	if first.GetImage() != managedReference("3.12") || first.GetWorkspace() != "ws" ||
		first.GetFunction().GetSlots() != 2 || first.GetFunction().GetHandler() != "reports:summarize" ||
		first.GetEnvironment()["MODE"] != "test" ||
		!strings.Contains(first.GetSource().GetUrl(), "/sources/"+first.GetSource().GetSha256()+".zip") {
		t.Fatalf("start command %v", first)
	}
	if len(first.GetSecrets()) != 1 || first.GetSecrets()["TOKEN"] != "hunter2-hunter2" {
		t.Fatalf("the start carries %d secrets, want only the one its release names", len(first.GetSecrets()))
	}
	if len(first.GetVolumes()) != 1 {
		t.Fatalf("the start mounts %v", first.GetVolumes())
	}
	if mount, bucket := first.GetVolumes()[0], first.GetVolumes()[0].GetCloudBucket(); !mount.GetReadOnly() ||
		bucket.GetBucket() != "user-models" || bucket.GetPrefix() != "v1/" ||
		bucket.GetAccessKeyId() != "AKIAEXAMPLE" || bucket.GetSecretAccessKey() != "secret-value" {
		t.Fatalf("cloud bucket mount %v", mount)
	}
	for id, ports := range map[uuid.UUID]int{sandbox: 0, pod: 1} {
		if s := sent[id.String()]; s.GetPod() == nil || len(s.GetPod().GetPorts()) != ports || !s.GetCheckpointable() {
			t.Fatalf("pod start %v, want %d ports to wait for and checkpoints", s, ports)
		}
	}
	closeSession()

	stream = open(t, ctx, h.client)
	if again := starts(stream); again[container.String()] == nil {
		t.Fatalf("after reconnect got %v, want the starts again", again)
	}

	newer := open(t, ctx, h.client)
	receive(t, newer)
	if err := sessionEnd(t, stream); status.Code(err) != codes.Aborted {
		t.Fatalf("superseded session ended with %v, want Aborted", err)
	}
}

func TestAHostKeepsTheFeaturesItsAgentLastReported(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	for _, c := range []struct {
		name     string
		features []hostproto.AgentFeature
		want     []string
	}{
		{"an agent that runs database nodes as their own uids", []hostproto.AgentFeature{hostproto.AgentFeature_AGENT_FEATURE_DATABASE_IDENTITY}, []string{string(compute.AgentDatabaseIdentity)}},
		{"an agent that names no feature", nil, []string{}},
	} {
		sessionCtx, cancel := context.WithCancel(ctx)
		h.helloSettled(sessionCtx, host, &hostproto.Hello{BootId: "boot-1", AgentVersion: "v1", Features: c.features})
		if got := dbtest.One[[]string](t, h.pool, "select agent_features from hosts where id = $1", uuid.UUID(host)); !slices.Equal(got, c.want) {
			t.Errorf("%s: the host has features %v, want %v", c.name, got, c.want)
		}
		cancel()
	}
}

func TestAHostsAbilitiesAreWhatItsAgentLastSaidOrUnknown(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	abilities := func() string {
		t.Helper()
		return dbtest.One[string](t, h.pool, `
select coalesce(runs_docker::text, 'unknown') || ' ' || coalesce(checkpoints::text, 'unknown') from hosts where id = $1`, uuid.UUID(host))
	}
	if got := abilities(); got != "unknown unknown" {
		t.Fatalf("a host that has not connected: docker and checkpoint are %q, want both unknown", got)
	}
	for _, c := range []struct {
		name string
		said *hostproto.HostAbilities
		want string
	}{
		{"a host that runs Docker workloads and cannot checkpoint", &hostproto.HostAbilities{Docker: true}, "true false"},
		{"a host that checkpoints and cannot run Docker workloads", &hostproto.HostAbilities{Checkpoint: true}, "false true"},
		{"an agent that does not say", nil, "unknown unknown"},
	} {
		sessionCtx, cancel := context.WithCancel(ctx)
		h.helloSettled(sessionCtx, host, &hostproto.Hello{BootId: "boot-1", AgentVersion: "v1", Abilities: c.said})
		if got := abilities(); got != c.want {
			t.Errorf("%s: docker and checkpoint are %q, want %q", c.name, got, c.want)
		}
		cancel()
	}
}

func TestReadyContainerClaimsCompletesAndReceivesCancels(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingContainer(host)
	stream := open(t, ctx, h.client)
	receive(t, stream)
	reportReady(t, stream, container)

	tasks, err := h.execution.Submit(t.Context(), execution.SubmitRequest{
		Workspace: ws, App: "reports", Function: "summarize",
		Inputs: []execution.TaskInput{
			{Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(`{"args": [1], "kwargs": {}}`)}},
			{Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(`{"args": [2], "kwargs": {}}`)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var claimed []*hostproto.ClaimedTask
	testkit.Eventually(t, "two tasks are claimed", func() bool {
		resp, err := h.client.ClaimTasks(ctx, &hostproto.ClaimTasksRequest{ContainerId: container.String(), MaxTasks: 2, WaitSeconds: 1})
		if err != nil {
			t.Fatal(err)
		}
		claimed = append(claimed, resp.GetTasks()...)
		return len(claimed) >= 2
	})
	if len(claimed) != 2 {
		t.Fatalf("claimed %d tasks, want 2", len(claimed))
	}

	complete := func(attempt string) error {
		_, err := h.client.CompleteTask(ctx, &hostproto.CompleteTaskRequest{
			ContainerId: container.String(), AttemptId: attempt,
			Outcome: &hostproto.CompleteTaskRequest_Success{Success: &hostproto.TaskSuccess{
				Encoding: hostproto.PayloadEncoding_PAYLOAD_ENCODING_JSON, Result: []byte("3"),
			}},
		})
		return err
	}
	if err := complete(claimed[0].GetAttemptId()); err != nil {
		t.Fatal(err)
	}

	other := claimed[1]
	var cancelled execution.TaskID
	for _, task := range tasks {
		if task.ID.String() == other.GetTaskId() {
			cancelled = task.ID
		}
	}
	if _, err := h.execution.CancelTask(t.Context(), ws, cancelled); err != nil {
		t.Fatal(err)
	}
	cancel := receive(t, stream).GetCancel()
	if cancel.GetAttemptId() != other.GetAttemptId() {
		t.Fatalf("cancel command %v", cancel)
	}
	if err := complete(other.GetAttemptId()); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("late completion: got %v, want FailedPrecondition", err)
	}

	_, otherCtx := h.enroll()
	if _, err := h.client.ClaimTasks(otherCtx, &hostproto.ClaimTasksRequest{ContainerId: container.String(), MaxTasks: 1}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("foreign claim: got %v, want PermissionDenied", err)
	}
	if _, err := h.client.ClaimTasks(t.Context(), &hostproto.ClaimTasksRequest{ContainerId: container.String()}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("claim without a token: got %v, want Unauthenticated", err)
	}
}

func TestPickledResultsKeepOnlyAValidDisplay(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ws, container := h.startingContainer(host)
	stream := open(t, ctx, h.client)
	receive(t, stream)
	reportReady(t, stream, container)
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nchart"))
	html := func(markup string) string {
		quoted, err := json.Marshal(markup)
		if err != nil {
			t.Fatal(err)
		}
		return `{"text": "x", "rich": {"kind": "html", "html": ` + string(quoted) + `}}`
	}
	displays := []struct {
		raw     string
		kept    bool
		hostile bool
	}{
		{raw: `{"text": "Table(rows=1)", "rich": {"kind": "html", "html": "<table><td>1</td></table>"}}`, kept: true},
		{raw: `{"text": "Chart()", "rich": {"kind": "image", "value_base64": "` + png + `"}}`, kept: true},
		{raw: `{"text": "x", "rich": {"kind": "image", "value_base64": "` + base64.StdEncoding.EncodeToString([]byte("<svg onload=alert(1)>")) + `"}}`},
		{raw: `{"text": "x", "rich": {"kind": "image", "value_base64": "` + png + `", "html": "<b>"}}`},
		{raw: `{"text": "x", "script": "alert(1)"}`},
		{raw: `{"text": "` + strings.Repeat("a", 64<<10+1) + `"}`},
		{raw: html(`<script>top.location="https://evil.example"</script>`)},
		{raw: html(`<script>top.location="https://evil.example"</script><i>i</i><div onclick="x()">d</div>`), kept: true, hostile: true},
		{raw: html(`<meta http-equiv="refresh" content="0;url=https://evil.example/"><base href="https://evil.example/"><a href="/login">sign in</a>` +
			`<iframe src="https://evil.example"><p>inside</p></iframe><form action="https://evil.example"><input name="q"></form>`), kept: true, hostile: true},
		{raw: html(`<link rel="stylesheet" href="https://evil.example/a.css"><img src="https://evil.example/pixel.png"><img src="data:image/png;base64,AA==" onerror="alert(1)">` +
			`<svg><a xlink:href="https://evil.example"><set attributeName="href" to="https://evil.example"/><text>t</text></a></svg>`), kept: true, hostile: true},
	}
	active := []string{"<script", "<meta", "<base", "<iframe", "<form", "<link", "<set", "href", "onerror", "onclick", "evil.example"}
	inputs := make([]execution.TaskInput, len(displays))
	for n := range inputs {
		inputs[n] = execution.TaskInput{Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(`{"args": [], "kwargs": {}}`)}}
	}
	if _, err := h.execution.Submit(t.Context(), execution.SubmitRequest{Workspace: ws, App: "reports", Function: "summarize", Inputs: inputs}); err != nil {
		t.Fatal(err)
	}
	claim := func() *hostproto.ClaimedTask {
		t.Helper()
		return testkit.Await(t, "a task to claim", func() (*hostproto.ClaimedTask, bool) {
			resp, err := h.client.ClaimTasks(ctx, &hostproto.ClaimTasksRequest{ContainerId: container.String(), MaxTasks: 1, WaitSeconds: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(resp.GetTasks()) != 1 {
				return nil, false
			}
			return resp.GetTasks()[0], true
		})
	}
	for n, d := range displays {
		claimed := claim()
		if _, err := h.client.CompleteTask(ctx, &hostproto.CompleteTaskRequest{
			ContainerId: container.String(), AttemptId: claimed.GetAttemptId(),
			Outcome: &hostproto.CompleteTaskRequest_Success{Success: &hostproto.TaskSuccess{
				Encoding: hostproto.PayloadEncoding_PAYLOAD_ENCODING_CLOUDPICKLE, Result: []byte("pickle"), Display: []byte(d.raw),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		result, err := h.execution.TaskResult(t.Context(), ws, execution.TaskID(uuid.MustParse(claimed.GetTaskId())))
		if err != nil || string(result.Data) != "pickle" {
			t.Fatalf("display %d: the result is kept whatever its display: %q %v", n, result.Data, err)
		}
		if (result.Display != nil) != d.kept {
			t.Fatalf("display %d kept = %v, want %v: %s", n, result.Display != nil, d.kept, result.Display)
		}
		for _, markup := range active {
			if d.hostile && strings.Contains(string(result.Display), markup) {
				t.Fatalf("display %d is stored with %q: %s", n, markup, result.Display)
			}
		}
		if d.kept && !d.hostile {
			var want, got any
			if err := json.Unmarshal([]byte(d.raw), &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(result.Display, &got); err != nil || !reflect.DeepEqual(want, got) {
				t.Fatalf("display %d is kept as sent: %s", n, result.Display)
			}
		}
	}
}

func TestUnstartableContainersFailAlone(t *testing.T) {
	t.Parallel()
	failAlone := func(t *testing.T, h *harness, stream hostStream, good uuid.UUID, failing map[uuid.UUID]string) {
		t.Helper()
		for {
			id := receive(t, stream).GetStart().GetContainerId()
			if id == good.String() {
				break
			}
			if id != "" {
				t.Fatalf("sent the start of %s, which cannot start", id)
			}
		}
		for container, want := range failing {
			var state, reason, message string
			testkit.Eventually(t, "the failing container stops", func() bool {
				if err := h.pool.QueryRow(t.Context(), `select state, coalesce(stop_reason, ''), coalesce(exit_message, '') from containers where id = $1`,
					container).Scan(&state, &reason, &message); err != nil {
					t.Fatal(err)
				}
				return state == "stopped"
			})
			if reason != "start_failed" || !strings.Contains(message, want) {
				t.Errorf("container %s/%s %q; want stopped/start_failed naming %q", state, reason, message, want)
			}
		}
	}
	t.Run("image and secrets", func(t *testing.T) {
		t.Parallel()
		h := start(t)
		host, ctx := h.enroll()
		failing := map[uuid.UUID]string{}
		_, unpinned := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12", "image_id": "img_0123456789abcdef01234567"}}`)
		failing[unpinned] = "image"
		_, runtimeless := h.startingWith(host, `{"handler": "reports:summarize", "image": {"python_version": "3.12"}}`)
		failing[runtimeless] = "runtime"
		_, missing := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"}, "secrets": ["TOKEN"]}`)
		failing[missing] = "TOKEN"
		_, engineless := h.startingWith(host, `{"name": "orders", "image": {},
			"pod": {"kind": "database", "command": ["start-engine"], "ports": {"engine": 5432}}}`)
		failing[engineless] = "engine"
		_, bucket := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"},
			"volumes": [{"name": "models", "mount_path": "/models", "cloud_bucket": {"bucket": "user-models", "region": "us-east-2",
			  "access_key_secret": "AWS_KEY", "secret_key_secret": "AWS_SECRET"}}]}`)
		failing[bucket] = "AWS_KEY"
		sealedWS, sealed := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"}, "secrets": ["SEALED_ELSEWHERE"]}`)
		failing[sealed] = "SEALED_ELSEWHERE"
		if _, err := secretstest.New(t, h.pool).Set(t.Context(), sealedWS, "SEALED_ELSEWHERE", "value"); err != nil {
			t.Fatal(err)
		}
		_, good := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"}}`)
		failAlone(t, h, open(t, ctx, h.client), good, failing)
	})
	t.Run("storage", func(t *testing.T) {
		t.Parallel()
		cfg := storagetest.Config(t)
		cfg.Workspaces = storage.WorkspaceBuckets{}
		h := serveWith(t, dbtest.New(t), cfg)
		host, ctx := h.enroll()
		_, volume := h.startingWith(host, `{"runtime": "python", "handler": "a:b", "image": {"python_version": "3.12"},
			"volumes": [{"name": "data", "mount_path": "data"}]}`)
		_, disk := h.startingWith(host, `{"runtime": "python", "handler": "a:b", "image": {"python_version": "3.12"},
			"disks": [{"name": "root", "size_bytes": 1073741824, "mount_path": "/data"}]}`)
		_, plain := h.startingWith(host, `{"runtime": "python", "handler": "a:b", "image": {"python_version": "3.12"}}`)
		failAlone(t, h, open(t, ctx, h.client), plain, map[uuid.UUID]string{volume: "storage grant", disk: "storage grant"})
	})
}

func (h *harness) addressPods(container uuid.UUID) {
	h.t.Helper()
	tx, err := h.pool.Begin(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(h.t.Context())) }()
	var workspace uuid.UUID
	if err := tx.QueryRow(h.t.Context(), `select workspace_id from containers where id = $1`, container).Scan(&workspace); err != nil {
		h.t.Fatal(err)
	}
	if err := execution.PodsChanged(h.t.Context(), tx, identity.WorkspaceID(workspace)); err != nil {
		h.t.Fatal(err)
	}
	if err := tx.Commit(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
}

func TestAHostLearnsThePodsEachContainerReachesByName(t *testing.T) {
	t.Parallel()
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, func(c *hostsession.Config) { c.PodTicketKey = public })
	host, ctx := h.enroll()
	mine := h.startingPod(host, "pod")
	h.addressPods(mine)
	sent := commands(t, open(t, ctx, h.client))
	const pod = "summarize.reports.internal=198.18.0.1"
	told := func(what string, containers ...uuid.UUID) {
		t.Helper()
		want := map[string]string{}
		for _, container := range containers {
			want[container.String()] = pod
		}
		for {
			msg := next(t, sent, func(m *hostproto.ServerMessage) bool { return m.GetInternalNetworks() != nil })
			if !bytes.Equal(msg.GetInternalNetworks().GetTicketKey(), public) {
				t.Fatalf("%s: the host was sent ticket key %x; want the server's", what, msg.GetInternalNetworks().GetTicketKey())
			}
			got := map[string]string{}
			for _, network := range msg.GetInternalNetworks().GetNetworks() {
				var pods []string
				for _, pod := range network.GetPods() {
					pods = append(pods, pod.GetName()+"="+pod.GetAddress())
				}
				for _, container := range network.GetContainerIds() {
					got[container] = strings.Join(pods, ",")
				}
			}
			if maps.Equal(got, want) {
				return
			}
			t.Logf("%s: the host was told %v; waiting for %v", what, got, want)
		}
	}
	told("at the start of its session", mine)
	theirs := h.startingPod(host, "pod")
	h.addressPods(theirs)
	told("with a second workspace on the host", mine, theirs)
	dbtest.Exec(t, h.pool, "update containers set block_network = true where id = $1", mine)
	if _, err := h.pool.Exec(t.Context(), `select pg_notify($1, $2)`, database.ChannelPodNames, host.String()); err != nil {
		t.Fatal(err)
	}
	told("with a container's network blocked", theirs)
}

func TestAHostsOpenPodConnectionsKeepTheirContainersInUse(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	container := h.startingPod(host, "pod")
	stream := open(t, ctx, h.client)
	report := func(containers ...string) {
		t.Helper()
		if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_PodConnections{
			PodConnections: &hostproto.PodConnections{ContainerIds: containers},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	held := func() bool {
		var live bool
		err := h.pool.QueryRow(t.Context(), `select expires_at > now() from container_leases where container_id = $1 and holder_id = $2`,
			container, host).Scan(&live)
		return err == nil && live
	}
	elsewhere, _ := h.enroll()
	foreign := h.startingPod(elsewhere, "pod")
	report(container.String(), uuid.NewString(), foreign.String())
	testkit.Eventually(t, "a container with pod connections open is held in use", held)
	if leases := dbtest.One[int](t, h.pool, `select count(*) from container_leases where container_id = $1`, foreign); leases != 0 {
		t.Fatalf("a host's report holds %d leases on another host's container; want none", leases)
	}
	report()
	testkit.Eventually(t, "a container whose pod connections closed is no longer held", func() bool { return !held() })
}
