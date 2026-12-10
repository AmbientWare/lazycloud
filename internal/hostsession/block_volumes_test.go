package hostsession_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type managedDatabase struct {
	id, volume uuid.UUID
	container  uuid.UUID
	workspace  identity.WorkspaceID
}

const engineMirror = "127.0.0.1:1/lazycloud/platform/engine@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

func (h *harness) database(host compute.HostID) managedDatabase {
	h.t.Helper()
	db := h.databaseWith(host, `{"name": "orders", "image": {"python_version": "3.12"},
		"secrets": ["LAZYCLOUD_DB_ORDERS_PASSWORD"],
		"pod": {"kind": "database", "command": ["start-engine"], "ports": {"engine": 5432},
		        "database": {"engine": "postgres", "size": "small", "durable": true}}}`)
	h.issuePassword(db)
	return db
}

func (h *harness) issuePassword(db managedDatabase) {
	h.t.Helper()
	if err := pgx.BeginFunc(h.t.Context(), h.pool, func(tx pgx.Tx) error {
		return h.secrets.SetDatabaseSecret(h.t.Context(), tx, db.workspace, "LAZYCLOUD_DB_ORDERS_PASSWORD", "issued")
	}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) databaseWith(host compute.HostID, spec string) managedDatabase {
	h.t.Helper()
	var parsed apitypes.WorkloadSpec
	if err := json.Unmarshal([]byte(spec), &parsed); err != nil {
		h.t.Fatal(err)
	}
	return h.databaseAs(host, spec, parsed.Pod.Database.Engine, parsed.Pod.Database.Durable)
}

func (h *harness) databaseAs(host compute.HostID, spec string, engine apitypes.DatabaseEngine, durable bool) managedDatabase {
	h.t.Helper()
	workspace, container := h.startingWith(host, spec)
	db := managedDatabase{container: container, workspace: workspace}
	workload := dbtest.One[uuid.UUID](h.t, h.pool, "select workload_id from containers where id = $1", container)
	d := dbtest.Database{Workspace: uuid.UUID(workspace), Name: "orders", Engine: engine, Workload: &workload}
	if durable {
		d.Volume = &dbtest.BlockVolume{
			Region: "us-east-2", Zone: "us-east-2a", EC2VolumeID: "vol-" + hex.EncodeToString(container[:])[:17], SizeGiB: 20,
			AttachHost: new(uuid.UUID(host)),
		}
	}
	rows := dbtest.NewDatabase(h.t, h.pool, d)
	db.id, db.volume = rows.ID, rows.Volume
	sealed, err := h.secrets.Seal(h.t.Context(), "database-engine:"+rows.ID.String(), []byte("engine-password"))
	if err != nil {
		h.t.Fatal(err)
	}
	dbtest.Exec(h.t, h.pool, "update databases set engine_password = $2 where id = $1", rows.ID, sealed)
	h.bind(host)
	return db
}

func (h *harness) bind(host compute.HostID) {
	h.t.Helper()
	dbtest.Exec(h.t, h.pool, `update hosts set kind = 'platform', account_id = null, market = 'on_demand', database_pool = true where id = $1`,
		uuid.UUID(host))
}

func (h *harness) containerOf(db managedDatabase, host compute.HostID) uuid.UUID {
	h.t.Helper()
	return dbtest.One[uuid.UUID](h.t, h.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select workspace_id, release_id, workload_id, 'starting', $2, 1, 1000, 1 << 28, now() from containers where id = $1 returning id`,
		db.container, uuid.UUID(host))
}

func openDatabaseHost(t *testing.T, ctx context.Context, client hostproto.HostServiceClient) hostStream {
	t.Helper()
	return openHello(t, ctx, client, &hostproto.Hello{BootId: "boot-1", DatabaseHost: true})
}

func TestADatabaseStartCarriesItsEngineItsVolumeAndItsStop(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name              string
		engine            apitypes.DatabaseEngine
		durable           bool
		image, stopSignal string
	}{
		{name: "durable postgres", engine: apitypes.Postgres, durable: true, image: platformimages.Postgres, stopSignal: "INT"},
		{name: "durable valkey", engine: apitypes.Valkey, durable: true, image: platformimages.Valkey, stopSignal: "TERM"},
		{name: "a valkey cache", engine: apitypes.Valkey, image: platformimages.Valkey, stopSignal: "TERM"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := start(t)
			host, ctx := h.enroll()
			db := h.databaseWith(host, fmt.Sprintf(`{"name": "orders", "image": {"python_version": "3.12"},
				"secrets": ["LAZYCLOUD_DB_ORDERS_PASSWORD"],
				"pod": {"kind": "database", "command": ["start-engine"], "ports": {"engine": 5432},
				        "database": {"engine": %q, "size": "small", "durable": %t}}}`, c.engine, c.durable))
			h.issuePassword(db)
			convertImage(t, h.pool, c.image, engineMirror)

			start := next(t, commands(t, openDatabaseHost(t, ctx, h.client)), func(m *hostproto.ServerMessage) bool {
				return m.GetStart().GetContainerId() == db.container.String()
			}).GetStart()
			pod := start.GetPod()
			if start.GetImage() != engineMirror || start.GetSource() != nil || start.GetPythonVersion() != "" || !pod.GetDatabase() {
				t.Fatalf("start %v, want the engine image %s with no source and no Python runtime", start, engineMirror)
			}
			mount := ""
			if c.durable {
				mount = databases.VolumeMount
			}
			if got := start.GetBlockVolume().GetMountPath(); got != mount || (start.GetBlockVolume() != nil) != c.durable {
				t.Fatalf("block volume %v, want it mounted at %q", start.GetBlockVolume(), mount)
			}
			if pod.GetStopSignal() != c.stopSignal || pod.GetStopGraceSeconds() != int32(execution.DatabaseStopGrace.Seconds()) {
				t.Fatalf("stop %s after %ds, want %s after %s", pod.GetStopSignal(), pod.GetStopGraceSeconds(), c.stopSignal, execution.DatabaseStopGrace)
			}
			if probe := pod.GetHealth(); len(probe.GetCommand()) == 0 || probe.GetIntervalSeconds() <= 0 || probe.GetFailures() <= 0 {
				t.Fatalf("health %v, want a command probed on an interval with a failure limit", probe)
			}
			if node := pod.GetDatabaseNode(); len(node.GetStatus()) == 0 || len(node.GetApply()) == 0 {
				t.Fatalf("database node %v, want the commands that read and change the engine's role", node)
			}
			uid := dbtest.One[int32](t, h.pool, "select engine_uid from databases where id = $1", db.id)
			if node := pod.GetDatabaseNode(); int64(node.GetEngineUid()) != int64(uid) || node.GetPlatformUid() != databases.PlatformUID {
				t.Fatalf("database node runs as engine %d and platform %d, want the database's %d and %d",
					node.GetEngineUid(), node.GetPlatformUid(), uid, databases.PlatformUID)
			}
		})
	}
}

func TestADatabaseStartWhoseReleaseDisagreesWithItsRowIsRefused(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		specEngine  apitypes.DatabaseEngine
		specDurable bool
		rowEngine   apitypes.DatabaseEngine
		rowDurable  bool
		rowMajor    int
	}{
		{name: "another engine", specEngine: apitypes.Valkey, specDurable: true, rowEngine: apitypes.Postgres, rowDurable: true},
		{name: "a release that keeps no data for a database with a volume", specEngine: apitypes.Valkey, rowEngine: apitypes.Valkey, rowDurable: true},
		{name: "a durable release for a database with no volume", specEngine: apitypes.Valkey, specDurable: true, rowEngine: apitypes.Valkey},
		{name: "a database of a version the platform has no image of", specEngine: apitypes.Valkey, specDurable: true, rowEngine: apitypes.Valkey, rowDurable: true, rowMajor: 100},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := start(t)
			host, ctx := h.enroll()
			db := h.databaseAs(host, fmt.Sprintf(`{"name": "orders", "image": {"python_version": "3.12"},
				"secrets": ["LAZYCLOUD_DB_ORDERS_PASSWORD"],
				"pod": {"kind": "database", "command": ["start-engine"], "ports": {"engine": 5432},
				        "database": {"engine": %q, "size": "small", "durable": %t}}}`, c.specEngine, c.specDurable), c.rowEngine, c.rowDurable)
			dbtest.Exec(t, h.pool, `update databases set major_version = major_version + $2 where id = $1`, db.id, c.rowMajor)
			if err := pgx.BeginFunc(t.Context(), h.pool, func(tx pgx.Tx) error {
				return h.secrets.SetDatabaseSecret(t.Context(), tx, db.workspace, "LAZYCLOUD_DB_ORDERS_PASSWORD", "issued")
			}); err != nil {
				t.Fatal(err)
			}
			convertImage(t, h.pool, platformimages.Valkey, engineMirror)
			sent := h.synced(host, commands(t, openDatabaseHost(t, ctx, h.client)))
			if slices.ContainsFunc(sent, func(m *hostproto.ServerMessage) bool { return m.GetStart().GetContainerId() == db.container.String() }) {
				t.Fatal("the host was sent a start its database's row disagrees with")
			}
			var reason string
			testkit.Eventually(t, "the refused container stops", func() bool {
				reason = dbtest.One[string](t, h.pool, `select coalesce(stop_reason, '') from containers where id = $1`, db.container)
				return reason != ""
			})
			if reason != "start_failed" {
				t.Fatalf("the container's stop reason is %q, want its start failed", reason)
			}
		})
	}
}

func TestADatabaseHostIsSentNoWorkspaceStorageGrant(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	db := h.databaseWith(host, `{"name": "orders", "image": {"python_version": "3.12"},
		"volumes": [{"name": "data", "mount_path": "data"}], "secrets": ["LAZYCLOUD_DB_ORDERS_PASSWORD"],
		"pod": {"kind": "database", "command": ["start-engine"], "ports": {"engine": 5432},
		        "database": {"engine": "postgres", "size": "small", "durable": true}}}`)
	h.issuePassword(db)
	convertImage(t, h.pool, platformimages.Postgres, engineMirror)
	sent := h.synced(host, commands(t, openDatabaseHost(t, ctx, h.client)))
	if !slices.ContainsFunc(sent, func(m *hostproto.ServerMessage) bool { return m.GetStart().GetContainerId() == db.container.String() }) {
		t.Fatal("the database's start was not sent")
	}
	if slices.ContainsFunc(sent, func(m *hostproto.ServerMessage) bool { return m.GetStorageGrant() != nil }) {
		t.Fatal("the database's host was sent a workspace storage grant")
	}
}

func TestABlockVolumeHasOneHolderAndStaleOrLostLeasesAreRefused(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	db := h.database(host)
	acquire := &hostproto.AcquireBlockVolumeRequest{ContainerId: db.container.String()}

	if _, err := h.client.AcquireBlockVolume(ctx, acquire); status.Code(err) != codes.Unavailable {
		t.Fatalf("acquire before the host reported a boot: %v, want the agent told to try again", err)
	}
	openDatabaseHost(t, ctx, h.client)
	var grant *hostproto.AcquireBlockVolumeResponse
	testkit.Eventually(t, "the volume is granted once the session recorded the boot", func() bool {
		var err error
		grant, err = h.client.AcquireBlockVolume(ctx, acquire)
		if err != nil && status.Code(err) != codes.Unavailable {
			t.Fatalf("acquire: %v", err)
		}
		return err == nil
	})
	if !strings.HasPrefix(grant.GetEc2VolumeId(), "vol-") || !grant.GetFormatAllowed() {
		t.Fatalf("grant %v, want the EC2 volume and leave to format an empty one", grant)
	}
	again, err := h.client.AcquireBlockVolume(ctx, acquire)
	if err != nil || again.GetEpoch() != grant.GetEpoch() || again.GetEc2VolumeId() != grant.GetEc2VolumeId() {
		t.Fatalf("repeat acquire %v err=%v, want the grant %v again", again, err, grant)
	}

	second := h.containerOf(db, host)
	if _, err := h.client.AcquireBlockVolume(ctx, &hostproto.AcquireBlockVolumeRequest{ContainerId: second.String()}); status.Code(err) != codes.Aborted {
		t.Fatalf("acquire while another container holds the volume: %v, want the agent told to wait", err)
	}
	stale := grant.GetEpoch() - 1
	if _, err := h.client.ReportBlockVolumeMounted(ctx, &hostproto.ReportBlockVolumeMountedRequest{ContainerId: db.container.String(), Epoch: stale}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("mount reported under an earlier grant: %v", err)
	}
	if _, err := h.client.ReleaseBlockVolume(ctx, &hostproto.ReleaseBlockVolumeRequest{ContainerId: db.container.String(), Epoch: stale}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("release under an earlier grant: %v", err)
	}
	if _, err := h.client.ReportBlockVolumeMounted(ctx, &hostproto.ReportBlockVolumeMountedRequest{ContainerId: db.container.String(), Epoch: grant.GetEpoch()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.ReleaseBlockVolume(ctx, &hostproto.ReleaseBlockVolumeRequest{ContainerId: db.container.String(), Epoch: grant.GetEpoch()}); err != nil {
		t.Fatal(err)
	}

	dbtest.Exec(t, h.pool, "update block_volumes set state = 'lost', attach_host_id = null, holder_container_id = null where id = $1", db.volume)
	if _, err := h.client.AcquireBlockVolume(ctx, acquire); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("acquire of a volume EC2 no longer has: %v, want the start to fail", err)
	}
}

func TestAnAgentHoldsABlockVolumeOnlyForADatabaseContainerOnItsHost(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	db := h.database(host)
	openDatabaseHost(t, ctx, h.client)
	var grant *hostproto.AcquireBlockVolumeResponse
	testkit.Eventually(t, "the database's host is granted the volume", func() bool {
		var err error
		grant, err = h.client.AcquireBlockVolume(ctx, &hostproto.AcquireBlockVolumeRequest{ContainerId: db.container.String()})
		return err == nil
	})

	general, generalCtx := h.enroll()
	other, otherCtx := h.enroll()
	otherDB := h.database(other)
	_, function := h.startingWith(general, `{"handler": "reports:summarize", "image": {"python_version": "3.12"}}`)
	for _, c := range []struct {
		name      string
		ctx       context.Context
		container uuid.UUID
	}{
		{"a host the container is not on", generalCtx, db.container},
		{"the host of another database", otherCtx, db.container},
		{"a container of no database", generalCtx, function},
	} {
		if _, err := h.client.AcquireBlockVolume(c.ctx, &hostproto.AcquireBlockVolumeRequest{ContainerId: c.container.String()}); status.Code(err) != codes.NotFound {
			t.Errorf("acquire from %s: %v, want not found", c.name, err)
		}
		if _, err := h.client.ReportBlockVolumeMounted(c.ctx, &hostproto.ReportBlockVolumeMountedRequest{ContainerId: c.container.String(), Epoch: grant.GetEpoch()}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("mount reported from %s: %v, want it refused", c.name, err)
		}
		if _, err := h.client.ReleaseBlockVolume(c.ctx, &hostproto.ReleaseBlockVolumeRequest{ContainerId: c.container.String(), Epoch: grant.GetEpoch()}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("release from %s: %v, want it refused", c.name, err)
		}
	}
	if holder := dbtest.One[uuid.UUID](t, h.pool, "select holder_container_id from block_volumes where id = $1 and released_at is null", db.volume); holder != db.container {
		t.Fatalf("the volume is held by %s, want its database's container %s", holder, db.container)
	}
	if free := dbtest.One[bool](t, h.pool, "select holder_container_id is null from block_volumes where id = $1", otherDB.volume); !free {
		t.Fatal("the other database's volume was granted")
	}
}

func TestAGrownBlockVolumeIsResizedOnItsHostUntilAcknowledged(t *testing.T) {
	t.Parallel()
	h := start(t, func(c *hostsession.Config) { c.ResizeAckWait = time.Millisecond })
	host, ctx := h.enroll()
	db := h.database(host)
	stream := openDatabaseHost(t, ctx, h.client)
	in := commands(t, stream)
	var grant *hostproto.AcquireBlockVolumeResponse
	testkit.Eventually(t, "the database's host is granted the volume", func() bool {
		var err error
		grant, err = h.client.AcquireBlockVolume(ctx, &hostproto.AcquireBlockVolumeRequest{ContainerId: db.container.String()})
		return err == nil
	})
	dbtest.Exec(t, h.pool, "with grown as (update block_volumes set size_gib = 40, target_gib = 40 where id = $1) select pg_notify($2, $3)",
		db.volume, string(database.ChannelHost), uuid.UUID(host).String())
	if _, err := h.client.ReportBlockVolumeMounted(ctx, &hostproto.ReportBlockVolumeMountedRequest{ContainerId: db.container.String(), Epoch: grant.GetEpoch()}); err != nil {
		t.Fatal(err)
	}
	grown := func(m *hostproto.ServerMessage) bool { return m.GetResizeBlockVolume().GetSizeGib() == 40 }
	command := next(t, in, grown)
	if resize := command.GetResizeBlockVolume(); resize.GetContainerId() != db.container.String() || resize.GetEpoch() != grant.GetEpoch() {
		t.Fatalf("resize %v, want the holder %s at epoch %d", resize, db.container, grant.GetEpoch())
	}
	if again := next(t, in, grown); again.GetCommandId() != command.GetCommandId() {
		t.Fatalf("the unacknowledged resize came again as %s, want %s", again.GetCommandId(), command.GetCommandId())
	}
	if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Ack{Ack: &hostproto.Ack{CommandId: command.GetCommandId()}}}); err != nil {
		t.Fatal(err)
	}
	reportReady(t, stream, execution.ContainerID(db.container))
	testkit.Eventually(t, "the session applies the report after the acknowledgement", func() bool {
		return dbtest.One[string](t, h.pool, "select state from containers where id = $1", db.container) == "ready"
	})
	if slices.ContainsFunc(h.synced(host, in)[1:], func(m *hostproto.ServerMessage) bool { return grown(m) }) {
		t.Fatal("the resize came again after the host acknowledged it")
	}
}

func TestADatabaseHostIsNeverAVolumePeer(t *testing.T) {
	t.Parallel()
	h := start(t)
	bound, boundCtx := h.enroll()
	general, generalCtx := h.enroll()
	reader, readerCtx := h.enroll()
	dbtest.Exec(t, h.pool, "update hosts set region = 'us-east-2'")
	db := h.database(bound)
	spec := `{"handler": "a:b", "image": {"python_version": "3.12"}, "volumes": [{"name": "data", "mount_path": "data"}]}`
	release := dbtest.One[uuid.UUID](t, h.pool, `
with wl as (insert into workloads (app_id, kind, name, desired_state)
            select w.app_id, 'function', 'reader', 'active' from workloads w join containers c on c.workload_id = w.id where c.id = $1 returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, $2::jsonb, sha256('reader'), sha256('src') from wl returning id, workload_id)
select id from rel`, db.container, spec)
	dbtest.Exec(t, h.pool, "update workloads set active_release_id = $1, next_version = 2 where id = (select workload_id from releases where id = $1)", release)
	on := func(host compute.HostID) uuid.UUID {
		return dbtest.One[uuid.UUID](t, h.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select $1, id, workload_id, 'starting', $3, 1, 1000, 1 << 28, now() from releases where id = $2 returning id`,
			uuid.UUID(db.workspace), release, uuid.UUID(host))
	}
	on(general)
	mine := on(reader)

	started := func(m *hostproto.ServerMessage) bool { return m.GetStart() != nil }
	next(t, commands(t, openHello(t, generalCtx, h.client, &hostproto.Hello{BootId: "boot-1", PeerAddress: "10.0.0.2:12122"})), started)
	convertImage(t, h.pool, platformimages.Postgres, engineMirror)
	next(t, commands(t, openHello(t, boundCtx, h.client, &hostproto.Hello{BootId: "boot-1", DatabaseHost: true, PeerAddress: "10.0.0.9:12122"})), started)
	if address := dbtest.One[string](t, h.pool, "select peer_address from hosts where id = $1", uuid.UUID(bound)); address != "" {
		t.Fatalf("the database's host is recorded as serving a volume cache at %s", address)
	}
	dbtest.Exec(t, h.pool, "update hosts set peer_address = '10.0.0.9:12122' where id = $1", uuid.UUID(bound))

	s := next(t, commands(t, open(t, readerCtx, h.client)), func(m *hostproto.ServerMessage) bool {
		return m.GetStart().GetContainerId() == mine.String()
	}).GetStart()
	if want := []string{"10.0.0.2:12122"}; !slices.Equal(s.GetVolumePeers(), want) {
		t.Fatalf("the start names peers %v, want only the general host %v", s.GetVolumePeers(), want)
	}
}

func TestAHostsVolumeWaitAndUnhealthyReportsReachExecution(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	db := h.database(host)
	stream := openDatabaseHost(t, ctx, h.client)
	report := func(phase hostproto.ContainerPhase) {
		t.Helper()
		if err := stream.Send(&hostproto.HostMessage{Body: &hostproto.HostMessage_Container{Container: &hostproto.ContainerReport{
			ContainerId: db.container.String(), Phase: phase, ObservedAt: timestamppb.Now(),
		}}}); err != nil {
			t.Fatal(err)
		}
	}
	report(hostproto.ContainerPhase_CONTAINER_PHASE_WAITING_FOR_VOLUME)
	testkit.Eventually(t, "the container's wait for its volume is recorded", func() bool {
		return dbtest.One[bool](t, h.pool, "select volume_wait_at is not null and volume_ready_at is null from containers where id = $1", db.container)
	})
	report(hostproto.ContainerPhase_CONTAINER_PHASE_UNHEALTHY)
	testkit.Eventually(t, "the unhealthy container drains", func() bool {
		return dbtest.One[string](t, h.pool, "select state from containers where id = $1", db.container) == "draining"
	})
}

func TestAnAgentWhoseRoleDiffersFromItsHostsIsRefused(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name            string
		bound, reported bool
	}{
		{name: "a general agent on a database's host", bound: true},
		{name: "a database agent on a general host", reported: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := start(t)
			host, ctx := h.enroll()
			if c.bound {
				h.database(host)
			}
			stream := openHello(t, ctx, h.client, &hostproto.Hello{BootId: "boot-1", DatabaseHost: c.reported})
			if err := sessionEnd(t, stream); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("session ended with %v, want the role refused", err)
			}
		})
	}
}

func TestADatabaseNodeIsDirectedOnlyThroughItsOwnHost(t *testing.T) {
	t.Parallel()
	h := start(t, func(c *hostsession.Config) { c.DatabaseNodeHold = 50 * time.Millisecond })
	host, ctx := h.enroll()
	db := h.database(host)
	directive, err := h.client.DatabaseNode(ctx, &hostproto.DatabaseNodeReport{ContainerId: db.container.String(), Sequence: 1})
	if err != nil {
		t.Fatal(err)
	}
	if directive.GetRole() != hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY || directive.GetSync() ||
		directive.GetPrimaryHost() != "orders.db.internal" || directive.GetPrimaryPort() <= 0 {
		t.Fatalf("directive %v, want a database's one node to be its primary, waiting for no standby, at its own address", directive)
	}
	held, err := h.client.DatabaseNode(ctx, &hostproto.DatabaseNodeReport{
		ContainerId: db.container.String(), Sequence: 2, Held: directive,
		Role: hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY, EngineUp: true,
		VolumeUsedBytes: 3 << 30, VolumeTotalBytes: 20 << 30,
	})
	if err != nil || !proto.Equal(held, directive) {
		t.Fatalf("a node that holds its directive got %v, %v; want the same directive once the hold ends", held, err)
	}
	if used := dbtest.One[int64](t, h.pool, "select volume_used_bytes from database_node_reports where container_id = $1", db.container); used != 3<<30 {
		t.Fatalf("the node's report keeps %d bytes used on its volume, want the 3 GiB it reported", used)
	}

	general, generalCtx := h.enroll()
	_, otherCtx := h.enroll()
	_, function := h.startingWith(general, `{"handler": "reports:summarize", "image": {"python_version": "3.12"}}`)
	for _, c := range []struct {
		name      string
		ctx       context.Context
		container uuid.UUID
		stopped   bool
	}{
		{name: "a host the container is not on", ctx: otherCtx, container: db.container},
		{name: "a container of no database", ctx: generalCtx, container: function},
		{name: "a stopped container", ctx: ctx, container: db.container, stopped: true},
	} {
		if c.stopped {
			dbtest.Exec(t, h.pool, "update containers set state = 'stopped', stopped_at = now(), stop_reason = 'stopped' where id = $1", c.container)
		}
		if _, err := h.client.DatabaseNode(c.ctx, &hostproto.DatabaseNodeReport{ContainerId: c.container.String(), Sequence: 3}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("report from %s: %v, want it refused", c.name, err)
		}
	}
}
