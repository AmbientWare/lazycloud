package compute_test

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestAgentReleasesRollOutInStagesAndUpdatingHostsStayUnlost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	host := compute.NewTestHost(t, o.pool, compute.TestHost{})
	bucket := dbtest.One[int](t, o.pool, "select rollout_bucket from hosts where id = $1", uuid.UUID(host))
	offeredAt := func(percent int) bool {
		t.Helper()
		if err := o.compute.PublishAgentRelease(t.Context(), compute.AgentRelease{
			Version: "2.0.0", SHA256: map[string]string{"amd64": strings.Repeat("c", 64)}, RolloutPercent: percent,
		}); err != nil {
			t.Fatal(err)
		}
		openAgent(t, o, host, "1.0.0", "")
		update, err := o.compute.OfferUpdate(t.Context(), host)
		if err != nil {
			t.Fatal(err)
		}
		return update != nil
	}
	if !offeredAt(bucket + 1) {
		t.Fatal("a rollout that reaches the host did not offer it the release")
	}
	dbtest.Exec(t, o.pool, "update hosts set last_seen_at = now() - interval '1 minute' where id = $1", uuid.UUID(host))
	dbtest.ServingServer(t, o.pool)
	if stale, err := compute.StaleHosts(ctx, o.pool, nil, 100); err != nil || len(stale) != 0 {
		t.Fatalf("stale hosts %v (%v), want none while the host restarts into its update", stale, err)
	}
	if offeredAt(bucket) {
		t.Fatal("a rollout narrowed to end before the host still offered it the release")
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
	openSession(t, o, host, open)
}
