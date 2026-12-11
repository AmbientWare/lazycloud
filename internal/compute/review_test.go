package compute_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestConnectionsCannotChooseExternalIDsOrShareRoles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, _, _ := connectionFleet(t)
	alice, bob, carol := newUser(t, o.pool, "alice@example.com"), newUser(t, o.pool, "bob@example.com"), newUser(t, o.pool, "carol@example.com")
	role := "arn:aws:iam::222222222222:role/shared"
	for name, req := range map[string]compute.ConnectRequest{
		"a chosen external ID":       {AWSAccountID: "222222222222", RoleARN: role, ExternalID: strings.Repeat("x", 40)},
		"a role in another account":  {AWSAccountID: "111111111111", RoleARN: role},
		"the platform's own account": {AWSAccountID: "111122223333"},
	} {
		if _, err := o.compute.Connect(ctx, alice, req); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Errorf("%s: %v, want Invalid", name, err)
		}
	}
	if _, err := o.compute.Connect(ctx, alice, compute.ConnectRequest{AWSAccountID: "222222222222", RoleARN: role}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.compute.Connect(ctx, bob, compute.ConnectRequest{AWSAccountID: "222222222222", RoleARN: role}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("connect another account to the same role: %v, want Conflict", err)
	}
	if _, err := o.compute.Connect(ctx, alice, compute.ConnectRequest{AWSAccountID: "333333333333"}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("connect a second AWS account: %v, want Conflict", err)
	}

	conn := connect(t, o, carol, "444444444444")
	if again := connect(t, o, carol, "444444444444"); again.ID != conn.ID || again.Pending.ID != conn.Pending.ID {
		t.Fatalf("repeat connect made %s/%s, want the unfinished setup %s/%s", again.ID, again.Pending.ID, conn.ID, conn.Pending.ID)
	}
	if removing, err := o.compute.Disconnect(ctx, carol); err != nil || removing == nil {
		t.Fatalf("disconnect: %+v %v, want the removal under way", removing, err)
	}
	if _, err := o.compute.Connect(ctx, carol, compute.ConnectRequest{AWSAccountID: "444444444444"}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("connect while removing: %v, want Conflict", err)
	}
}

func TestABoughtHostThatCannotTakeItsContainerCoolsItsOffer(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, gib)
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("first pass %+v, want one host", result)
	}
	bought := *capacityHost(t, o, container)
	first := dbtest.One[string](t, o.pool, "select region || '/' || instance_type || '/' || market from hosts where id = $1", bought)
	if result := planCapacity(t, o); result.Requested != 0 {
		t.Fatalf("pass while the host is on the way %+v, want nothing more bought", result)
	}
	dbtest.Exec(t, o.pool, `update hosts set phase = 'ready', state = 'online', last_seen_at = now(), token_hash = sha256('t'),
	                cpu_millis = 500, memory_bytes = 1 << 30 where id = $1`, bought)
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("pass after the host joined too small %+v, want another host", result)
	}
	second := dbtest.One[string](t, o.pool, "select h.region || '/' || h.instance_type || '/' || h.market from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1", container)
	if second == first {
		t.Fatalf("bought %s again, want another offer once %s cooled down", second, first)
	}

	t.Run("a type whose hosts report less memory is not bought for work that needs the nominal size", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, 4*gib)
		const boughtType = "select h.instance_type from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1"
		planCapacity(t, o)
		nominal := dbtest.One[string](t, o.pool, boughtType, container)
		dbtest.Exec(t, o.pool, "update containers set capacity_host_id = null where id = $1", container)
		dbtest.Exec(t, o.pool, "delete from hosts")
		reported := fleetHost(t, o, compute.PhaseReady, nominal, "i-0000000000000fa01")
		dbtest.Exec(t, o.pool, "update hosts set memory_bytes = 3 * (1::bigint << 30), session_epoch = 1 where id = $1", uuid.UUID(reported))
		planCapacity(t, o)
		if again := dbtest.One[string](t, o.pool, boughtType, container); again == nominal {
			t.Fatalf("bought %s again, want a larger type than its hosts report", again)
		}
	})
}

func TestAgentReleasesRollOutInStagesAndUpdatingHostsStayUnlost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	release := compute.AgentRelease{Version: "2.0.0", SHA256: map[string]string{"amd64": strings.Repeat("c", 64)}, RolloutPercent: 50}
	if err := o.compute.PublishAgentRelease(ctx, release); err != nil {
		t.Fatal(err)
	}
	reached := 0
	var updating compute.HostID
	for range 40 {
		host := compute.NewTestHost(t, o.pool, compute.TestHost{})
		openAgent(t, o, host, "1.0.0", "")
		update, err := o.compute.OfferUpdate(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		if update != nil {
			reached++
			updating = host
		}
	}
	if reached == 0 || reached == 40 {
		t.Fatalf("a 50%% rollout reached %d of 40 hosts", reached)
	}
	dbtest.Exec(t, o.pool, "update hosts set last_seen_at = now() - interval '1 minute' where id = $1", uuid.UUID(updating))
	dbtest.ServingServer(t, o.pool)
	stale, err := compute.StaleHosts(ctx, o.pool, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range stale {
		if h.ID == updating {
			t.Fatal("a host restarting into an update counted as stale")
		}
	}
	release.RolloutPercent = 0
	if err := o.compute.PublishAgentRelease(ctx, release); err != nil {
		t.Fatalf("narrow the rollout: %v", err)
	}
	openAgent(t, o, updating, "1.0.0", "")
	if update, err := o.compute.OfferUpdate(ctx, updating); err != nil || update != nil {
		t.Fatalf("a 0%% rollout offered %+v %v", update, err)
	}

	build := func(version, agent string) string {
		t.Helper()
		b, err := compute.ReleaseBuild(map[string]io.Reader{"amd64": releaseArchive(t, version, agent)})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	publishBuild := func(version, b string) {
		t.Helper()
		if err := o.compute.PublishAgentRelease(ctx, compute.AgentRelease{
			Version: version, SHA256: map[string]string{"amd64": strings.Repeat(version[:1], 64)}, RolloutPercent: 100, Build: b,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if build("3.0.0", "agent") != build("4.0.0", "agent") || build("4.0.0", "agent") == build("5.0.0", "agent v5") {
		t.Fatal("a release's build follows its VERSION file or misses a change of its agent")
	}
	publishBuild("3.0.0", build("3.0.0", "agent"))
	same := compute.NewTestHost(t, o.pool, compute.TestHost{})
	openAgent(t, o, same, "3.0.0", "")
	publishBuild("4.0.0", build("4.0.0", "agent"))
	if update, err := o.compute.OfferUpdate(ctx, same); err != nil || update != nil {
		t.Fatalf("update for a host of the target's build: %+v %v", update, err)
	}
	publishBuild("5.0.0", build("5.0.0", "agent v5"))
	if update, err := o.compute.OfferUpdate(ctx, same); err != nil || update == nil || update.Version != "5.0.0" {
		t.Fatalf("update for a host of another build: %+v %v", update, err)
	}
}

func TestAHostTakesWorkThroughAnUpdateAndIsOfferedAFailedOneAgain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{})
	openAgent(t, o, host, "1.0.0", "")
	if err := o.compute.PublishAgentRelease(ctx, compute.AgentRelease{
		Version: "2.0.0", SHA256: map[string]string{"amd64": strings.Repeat("c", 64)}, RolloutPercent: 100,
	}); err != nil {
		t.Fatal(err)
	}
	offered := func() bool {
		t.Helper()
		update, err := o.compute.OfferUpdate(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		return update != nil
	}
	windowEnded := func(ago string) {
		t.Helper()
		dbtest.Exec(t, o.pool, "update hosts set updating_until = now() - $2::interval where id = $1", uuid.UUID(host), ago)
	}
	takesWork := func(when string) {
		t.Helper()
		pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 100, gib/8)
		if n := place(t, o); n != 1 {
			t.Fatalf("placed %d containers on a host %s, want 1", n, when)
		}
	}
	takesWork("due an agent update")
	if !offered() || offered() {
		t.Fatal("want one offer per update window")
	}
	takesWork("installing an agent update")
	windowEnded("1 second")
	if offered() {
		t.Fatal("the update was offered again as soon as its window ended")
	}
	windowEnded("1 day")
	if !offered() {
		t.Fatal("an update that did not install was not offered again")
	}
	openAgent(t, o, host, "1.0.0", "")
	if !offered() {
		t.Fatal("a new session was not offered the update")
	}
	openAgent(t, o, host, "1.0.0", "2.0.0")
	if offered() {
		t.Fatal("a host that rolled back from the release was offered it again")
	}
	openAgent(t, o, host, "2.0.0", "")
	if offered() {
		t.Fatal("a host on the target release was offered it")
	}
}

func TestAHostEntersServiceOnlyOnTheReleaseItShouldRun(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	if err := o.compute.PublishAgentRelease(ctx, compute.AgentRelease{
		Version: "0.2.23", SHA256: map[string]string{"amd64": strings.Repeat("c", 64)}, RolloutPercent: 100,
	}); err != nil {
		t.Fatal(err)
	}
	phaseOf := func(host compute.HostID) compute.Phase {
		t.Helper()
		phase, _ := hostPhase(t, o.pool, host)
		return compute.Phase(phase)
	}

	reserve := compute.NewTestHost(t, o.pool, compute.TestHost{Phase: compute.PhaseResuming})
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, gib)
	openAgent(t, o, reserve, "0.2.13", "")
	if phase := phaseOf(reserve); phase != compute.PhaseJoining {
		t.Fatalf("a reserve that resumed on an older release is %s, want joining until it updates", phase)
	}
	if n := place(t, o); n != 0 {
		t.Fatalf("placed %d containers on a host that has yet to update", n)
	}
	if update, err := o.compute.OfferUpdate(ctx, reserve); err != nil || update == nil || update.Version != "0.2.23" {
		t.Fatalf("update offered to the resumed reserve: %+v %v", update, err)
	}
	openAgent(t, o, reserve, "0.2.23", "")
	if phase := phaseOf(reserve); phase != compute.PhaseReady {
		t.Fatalf("the reserve is %s once its agent runs the target, want ready", phase)
	}
	if n := place(t, o); n != 1 {
		t.Fatalf("placed %d containers once the host runs the target, want 1", n)
	}
	if got := containerHost(t, o.pool, container); got == nil || *got != uuid.UUID(reserve) {
		t.Fatalf("container on %v, want the resumed reserve", got)
	}

	rolledBack := compute.NewTestHost(t, o.pool, compute.TestHost{Phase: compute.PhaseJoining})
	openAgent(t, o, rolledBack, "0.2.13", "0.2.23")
	if phase := phaseOf(rolledBack); phase != compute.PhaseReady {
		t.Fatalf("a host that rolled back from the target is %s, want ready on the release it keeps", phase)
	}
}

func TestAJoiningHostDueAnUpdateIsNeverLeftUnableToServe(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	config := machineConfig()
	config.Fleet.BootTimeout = 10 * time.Minute
	o := newOwners(t, config)
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	target := func(version string) {
		t.Helper()
		if err := o.compute.PublishAgentRelease(ctx, compute.AgentRelease{
			Version: version, SHA256: map[string]string{"amd64": strings.Repeat("c", 64)}, RolloutPercent: 100,
		}); err != nil {
			t.Fatal(err)
		}
	}
	joinsBehind := func() compute.HostID {
		t.Helper()
		host := compute.NewTestHost(t, o.pool, compute.TestHost{Phase: compute.PhaseJoining})
		openAgent(t, o, host, "0.2.13", "")
		state := dbtest.One[string](t, o.pool, "select phase || ': ' || phase_message from hosts where id = $1", uuid.UUID(host))
		if !strings.HasPrefix(state, "joining: Updating") {
			t.Fatalf("a host that joined behind the target is %q, want joining and said to be updating", state)
		}
		return host
	}
	phaseOf := func(host compute.HostID) string {
		t.Helper()
		phase, _ := hostPhase(t, o.pool, host)
		return phase
	}
	offered := func(host compute.HostID) bool {
		t.Helper()
		update, err := o.compute.OfferUpdate(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		return update != nil
	}
	target("0.2.13")
	target("0.2.23")

	withdrawn := joinsBehind()
	target("0.2.13")
	if phase := phaseOf(withdrawn); phase != "ready" {
		t.Fatalf("a host on the release the target moved back to is %s, want ready with no new session", phase)
	}

	target("0.2.23")
	failing := joinsBehind()
	if !offered(failing) || offered(failing) {
		t.Fatal("want one offer per update window")
	}
	dbtest.Exec(t, o.pool, "update hosts set updating_until = now() - interval '1 second' where id = $1", uuid.UUID(failing))
	if !offered(failing) {
		t.Fatal("an update that did not install on a joining host was not offered again when its window ended")
	}
	if phase := phaseOf(failing); phase != "joining" {
		t.Fatalf("a host retrying its update is %s, want joining", phase)
	}
	dbtest.Exec(t, o.pool, "update hosts set phase_at = now() - make_interval(secs => $2) where id = $1",
		uuid.UUID(failing), (config.Fleet.BootTimeout / 2).Seconds())
	offered(failing)
	if phase := phaseOf(failing); phase != "ready" {
		t.Fatalf("a host whose update has not installed halfway through the time it may boot is %s, want ready on the release it has", phase)
	}
	pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 100, gib/8)
	if n := place(t, o); n != 1 {
		t.Fatalf("placed %d containers on the hosts that entered service, want 1", n)
	}
}

func openAgent(t *testing.T, o owners, host compute.HostID, version, rejected string) {
	t.Helper()
	open := compute.SessionOpen{BootID: "boot", Capacity: compute.Capacity{CPUMillis: 4000, MemoryBytes: 8 * gib}, AgentVersion: version, AgentUpdatable: true}
	if rejected != "" {
		open.AgentRejected = &rejected
	}
	if _, err := o.compute.OpenSession(t.Context(), host, open); err != nil {
		t.Fatal(err)
	}
}

func TestFleetConfigurationNeedsReachableEndpoints(t *testing.T) {
	t.Parallel()
	fleet := compute.Fleet{Regions: []string{"us-east-2"}, StorageRegion: "us-east-1"}
	for name, c := range map[string]compute.Config{
		"no storage region":    {InstallURL: "https://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", Fleet: compute.Fleet{Regions: []string{"us-east-2"}}},
		"no install URL":       {ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet},
		"plain HTTP install":   {InstallURL: "http://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet},
		"loopback install":     {InstallURL: "https://127.0.0.1", ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet},
		"no server address":    {InstallURL: "https://lazycloud.test", Fleet: fleet},
		"loopback server":      {InstallURL: "https://lazycloud.test", ServerAddress: "127.0.0.1:8081", Fleet: fleet},
		"plaintext to servers": {InstallURL: "https://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", ServerPlaintext: true, Fleet: fleet},
	} {
		if err := c.CheckFleet(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := (compute.Config{InstallURL: "https://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet}).CheckFleet(); err != nil {
		t.Fatalf("a reachable configuration: %v", err)
	}
	if err := (compute.Config{}).CheckFleet(); err != nil {
		t.Fatalf("a stack without a fleet: %v", err)
	}
}

func releaseArchive(t *testing.T, version, agent string) *bytes.Buffer {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, data := range map[string]string{hostproto.ReleaseVersionFile: version + "\n", "lazycloud-agent": agent} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return &archive
}
