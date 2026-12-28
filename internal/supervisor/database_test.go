package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const (
	primary = hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY
	standby = hostproto.DatabaseRole_DATABASE_ROLE_STANDBY
)

type nodeCall struct {
	report *hostproto.DatabaseNodeReport
	answer chan nodeAnswer
}

type nodeAnswer struct {
	directive *hostproto.DatabaseNodeDirective
	err       error
}

func (l *linkServer) DatabaseNode(ctx context.Context, report *hostproto.DatabaseNodeReport) (*hostproto.DatabaseNodeDirective, error) {
	call := &nodeCall{report: report, answer: make(chan nodeAnswer, 1)}
	select {
	case l.nodeCalls <- call:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case a := <-call.answer:
		return a.directive, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *nodeCall) direct(directive *hostproto.DatabaseNodeDirective) {
	c.answer <- nodeAnswer{directive: directive}
}

func (c *nodeCall) fail() {
	c.answer <- nodeAnswer{err: status.Error(codes.Unavailable, "the server is unreachable")}
}

func (h *harness) nodeCall(t *testing.T, what string, match func(*hostproto.DatabaseNodeReport) bool) *nodeCall {
	t.Helper()
	timeout := time.After(testkit.WaitLimit)
	for {
		select {
		case call := <-h.server.nodeCalls:
			if match(call.report) {
				return call
			}
		case <-timeout:
			t.Fatalf("the database node did not report %s", what)
			return nil
		}
	}
}

func anyReport(*hostproto.DatabaseNodeReport) bool { return true }

func holding(epoch int64) func(*hostproto.DatabaseNodeReport) bool {
	return func(r *hostproto.DatabaseNodeReport) bool { return r.GetHeld().GetEpoch() == epoch }
}

type fakeEngine struct {
	dir string
}

func (e fakeEngine) pod() *hostproto.PodProcess {
	return &hostproto.PodProcess{
		Command: []string{"sh", "-c", `if [ "$LAZYCLOUD_DATABASE_ROLE" = standby ] && [ -e "$0/diverged" ]; then
	[ "$LAZYCLOUD_DATABASE_REBUILD" = 1 ] || exit 77
	mv "$0/diverged" "$0/rebuilt"
fi
echo "$LAZYCLOUD_DATABASE_ROLE" > "$0/role"; echo $$ > "$0/pid"
echo "engine $LAZYCLOUD_DATABASE_ROLE epoch=$LAZYCLOUD_DATABASE_EPOCH sync=$LAZYCLOUD_DATABASE_SYNC primary=$LAZYCLOUD_DATABASE_PRIMARY_HOST:$LAZYCLOUD_DATABASE_PRIMARY_PORT"
exec sleep 1000`, e.dir},
		DatabaseNode: &hostproto.DatabaseNode{
			PlatformUid: uint32(os.Getuid()),
			Status:      []string{"sh", "-c", `{ cat "$0/status.$LAZYCLOUD_DATABASE_EPOCH" 2>/dev/null || cat "$0/status"; } && echo "role=$(cat "$0/role")"`, e.dir},
			Apply: []string{"sh", "-c", `echo "$LAZYCLOUD_DATABASE_ROLE $LAZYCLOUD_DATABASE_EPOCH" >> "$0/applied"
{ read -r _; read -r _; cat; } > "$0/credentials"; tr "\\0" "\\n" < /proc/$$/environ > "$0/environ"; cat "$0/refuse" 2>/dev/null; echo credentials_applied=1
[ "$LAZYCLOUD_DATABASE_ROLE" = "$(cat "$0/role")" ] || exit 75`, e.dir},
		},
	}
}

func (e fakeEngine) answers(t *testing.T, lines ...string) {
	t.Helper()
	e.write(t, "status", lines)
}

func (e fakeEngine) answersUnder(t *testing.T, epoch int64, lines ...string) {
	t.Helper()
	e.write(t, "status."+strconv.FormatInt(epoch, 10), lines)
}

func (e fakeEngine) write(t *testing.T, name string, lines []string) {
	t.Helper()
	next := filepath.Join(e.dir, name+".next")
	if err := os.WriteFile(next, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, filepath.Join(e.dir, name)); err != nil {
		t.Fatal(err)
	}
}

func (e fakeEngine) cannotFollow(t *testing.T) {
	t.Helper()
	e.write(t, "diverged", nil)
}

func (e fakeEngine) rebuilt() bool {
	_, err := os.Stat(filepath.Join(e.dir, "rebuilt"))
	return err == nil
}

func (e fakeEngine) stopsAnswering(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(e.dir, "status")); err != nil {
		t.Fatal(err)
	}
}

func (e fakeEngine) awaitApplied(t *testing.T, directive string) {
	t.Helper()
	testkit.Eventually(t, "the engine applies "+directive, func() bool {
		applied, _ := os.ReadFile(filepath.Join(e.dir, "applied"))
		return strings.Contains(string(applied), directive+"\n")
	})
}

func (e fakeEngine) pid(t *testing.T) int {
	t.Helper()
	recorded, err := os.ReadFile(filepath.Join(e.dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(recorded)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func engineStart(t *testing.T) func(*hostproto.SupervisorMessage) bool {
	return func(m *hostproto.SupervisorMessage) bool {
		t.Helper()
		if m.GetCommandExited() != nil {
			t.Fatalf("the pod's command was reported as exited: %v", m)
		}
		return said("", "engine ")(m)
	}
}

func startPrimary(t *testing.T) (*harness, *linkConn, fakeEngine) {
	t.Helper()
	engine := fakeEngine{dir: t.TempDir()}
	h := startSupervisor(t)
	c := h.accept()
	c.configurePod(t, engine.pod(), "")
	h.nodeCall(t, "before it starts", anyReport).direct(&hostproto.DatabaseNodeDirective{Epoch: 1, Role: primary})
	c.until(t, engineStart(t))
	return h, c, engine
}

func TestDatabaseEngineStartsOnlyAsTheServerDirects(t *testing.T) {
	t.Parallel()
	engine := fakeEngine{dir: t.TempDir()}
	h := startSupervisor(t)
	c := h.accept()
	c.configurePod(t, engine.pod(), "")
	first := h.nodeCall(t, "before it starts", anyReport)
	if first.report.GetHeld() != nil || first.report.GetEngineUp() {
		t.Fatalf("the first report %v", first.report)
	}
	first.fail()
	retry := h.nodeCall(t, "again after a refused report", anyReport)
	if retry.report.GetSequence() <= first.report.GetSequence() {
		t.Fatalf("report %d followed report %d", retry.report.GetSequence(), first.report.GetSequence())
	}
	retry.direct(&hostproto.DatabaseNodeDirective{Epoch: 7, Role: standby, PrimaryHost: "10.0.0.5", PrimaryPort: 5432})
	m, _ := c.until(t, engineStart(t))
	if got, want := m.GetOutput().GetData(), "engine standby epoch=7 sync=0 primary=10.0.0.5:5432"; got != want {
		t.Fatalf("the engine started as %q, not %q", got, want)
	}
}

func TestDatabaseEngineFollowsAChangedDirective(t *testing.T) {
	t.Parallel()
	h, c, engine := startPrimary(t)
	engine.answers(t)
	up := h.nodeCall(t, "an engine that answers", func(r *hostproto.DatabaseNodeReport) bool { return r.GetEngineUp() })
	up.direct(&hostproto.DatabaseNodeDirective{Epoch: 2, Role: primary, Sync: true})
	engine.awaitApplied(t, "primary 2")

	h.nodeCall(t, "the directive of epoch 2", holding(2)).direct(&hostproto.DatabaseNodeDirective{Epoch: 3, Role: standby, PrimaryHost: "10.0.0.5", PrimaryPort: 5432})
	m, _ := c.until(t, engineStart(t))
	if got, want := m.GetOutput().GetData(), "engine standby epoch=3 sync=0 primary=10.0.0.5:5432"; got != want {
		t.Fatalf("the engine started again as %q, not %q", got, want)
	}
	h.nodeCall(t, "a standby under the directive of epoch 3", func(r *hostproto.DatabaseNodeReport) bool {
		return r.GetRole() == standby && r.GetHeld().GetEpoch() == 3
	})
	c.drain(t)
	if err := h.exitResult(t); err != nil {
		t.Fatalf("drained database node returned %v", err)
	}
}

func TestDatabaseNodeReportsAChangedEngineWhileItsCallIsHeld(t *testing.T) {
	t.Parallel()
	h, _, engine := startPrimary(t)
	down := h.nodeCall(t, "the directive it started with", holding(1))
	if down.report.GetEngineUp() || down.report.GetRole() != hostproto.DatabaseRole_DATABASE_ROLE_UNSPECIFIED {
		t.Fatalf("the report of an engine that does not answer: %v", down.report)
	}

	engine.answers(t, "peer_connected=1", "peer_sync=1", "lag_bytes=42", "wal_level=replica")
	synced := h.nodeCall(t, "a connected peer", func(r *hostproto.DatabaseNodeReport) bool { return r.GetPeerConnected() })
	if r := synced.report; !r.GetEngineUp() || r.GetRole() != primary || !r.GetPeerSync() || r.GetLagBytes() != 42 ||
		r.GetHeld().GetEpoch() != 1 || r.GetSequence() <= down.report.GetSequence() {
		t.Fatalf("the report of a primary with a synchronous standby, after report %d: %v", down.report.GetSequence(), r)
	}

	engine.answers(t, "peer_connected=0", "peer_sync=0")
	alone := h.nodeCall(t, "a lost peer", func(r *hostproto.DatabaseNodeReport) bool { return r.GetEngineUp() && !r.GetPeerConnected() })
	if r := alone.report; r.GetPeerSync() || r.GetSequence() <= synced.report.GetSequence() {
		t.Fatalf("the report of a primary that lost its standby, after report %d: %v", synced.report.GetSequence(), r)
	}

	engine.stopsAnswering(t)
	h.nodeCall(t, "an engine that stopped answering", func(r *hostproto.DatabaseNodeReport) bool {
		return !r.GetEngineUp() && r.GetRole() == hostproto.DatabaseRole_DATABASE_ROLE_UNSPECIFIED && r.GetSequence() > alone.report.GetSequence()
	})
}

func TestDatabaseNodeClaimsASynchronousStandbyOnlyAsSeenUnderTheDirectiveItHolds(t *testing.T) {
	t.Parallel()
	h, _, engine := startPrimary(t)
	engine.answers(t, "peer_connected=1", "peer_sync=1")
	engine.answersUnder(t, 2, "peer_connected=1", "peer_sync=0")
	synced := h.nodeCall(t, "a synchronous standby", func(r *hostproto.DatabaseNodeReport) bool { return r.GetPeerSync() })
	synced.direct(&hostproto.DatabaseNodeDirective{Epoch: 2, Role: primary, Sync: true})
	if r := h.nodeCall(t, "the directive of epoch 2", holding(2)).report; r.GetPeerSync() {
		t.Fatalf("the first report under a directive the engine has not shown a synchronous standby under: %v", r)
	}
}

func TestDatabaseNodeReportsTheCredentialsItTookRetriesTheRefusedAndNeverEchoesTheirSecrets(t *testing.T) {
	t.Parallel()
	h, _, engine := startPrimary(t)
	engine.answers(t)
	engine.write(t, "refuse", []string{"credential_failed=etl"})
	h.nodeCall(t, "an engine that answers", func(r *hostproto.DatabaseNodeReport) bool { return r.GetEngineUp() }).direct(&hostproto.DatabaseNodeDirective{
		Epoch: 1, Role: primary, CredentialsVersion: 3, Secrets: &hostproto.DatabaseNodeSecrets{
			EnginePassword: "engine-password", Credentials: []*hostproto.DatabaseCredential{
				{Username: "postgres", Access: hostproto.DatabaseAccess_DATABASE_ACCESS_ADMIN, Verifier: "first-verifier", Id: "first-id"},
				{Username: "etl", Access: hostproto.DatabaseAccess_DATABASE_ACCESS_READ_ONLY, Verifier: "second-verifier", Id: "second-id"},
			},
		},
	})
	took := h.nodeCall(t, "credentials version 3 taken", func(r *hostproto.DatabaseNodeReport) bool { return r.GetCredentialsApplied() == 3 }).report
	if took.GetHeld().GetCredentialsVersion() != 3 || took.GetHeld().GetSecrets() != nil || !slices.Equal(took.GetCredentialsFailed(), []string{"etl"}) {
		t.Fatalf("the report after apply took version 3: %v, want version 3 held without its secrets and etl refused", took)
	}
	credentials, err := os.ReadFile(filepath.Join(engine.dir, "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "postgres admin first-verifier first-id\netl read_only second-verifier second-id\n"; string(credentials) != want {
		t.Errorf("apply was given credentials %q, want %q", credentials, want)
	}
	environ, err := os.ReadFile(filepath.Join(engine.dir, "environ"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(environ), "engine-password") || strings.Contains(string(environ), "verifier") {
		t.Errorf("apply's environment holds a secret:\n%s", environ)
	}
	if err := os.Remove(filepath.Join(engine.dir, "refuse")); err != nil {
		t.Fatal(err)
	}
	h.nodeCall(t, "the refused user taken once its name is free", func(r *hostproto.DatabaseNodeReport) bool {
		return r.GetCredentialsApplied() == 3 && len(r.GetCredentialsFailed()) == 0
	})
}

func TestDatabaseEngineKeepsRunningWhileTheServerIsUnreachable(t *testing.T) {
	t.Parallel()
	h, c, engine := startPrimary(t)
	engine.answers(t)
	pid := engine.pid(t)
	h.nodeCall(t, "an engine that answers", func(r *hostproto.DatabaseNodeReport) bool { return r.GetEngineUp() }).fail()
	for range 2 {
		h.nodeCall(t, "again during the outage", anyReport).fail()
	}
	h.nodeCall(t, "once the server is back", anyReport).direct(&hostproto.DatabaseNodeDirective{Epoch: 2, Role: primary})
	engine.awaitApplied(t, "primary 2")
	if now := engine.pid(t); now != pid {
		t.Fatalf("the engine was started again as process %d after the outage", now)
	}
	if err := unix.Kill(pid, 0); err != nil {
		t.Fatalf("the engine after the outage: %v", err)
	}
	c.drain(t)
	if err := h.exitResult(t); err != nil {
		t.Fatalf("drained database node returned %v", err)
	}
}

func TestDatabaseEngineRebuildsOnlyAfterTheServerAnswersItsRequestThatItMay(t *testing.T) {
	t.Parallel()
	asks := func(r *hostproto.DatabaseNodeReport) bool { return r.GetRebuild() }
	follows := func(rebuild bool) *hostproto.DatabaseNodeDirective {
		return &hostproto.DatabaseNodeDirective{Epoch: 3, Role: standby, PrimaryHost: "10.0.0.5", PrimaryPort: 5432, Rebuild: rebuild}
	}
	for _, tc := range []struct {
		name    string
		answer  *hostproto.DatabaseNodeDirective
		starts  string
		rebuilt bool
	}{
		{name: "the server answers that it may", answer: follows(true),
			starts: "engine standby epoch=3 sync=0 primary=10.0.0.5:5432", rebuilt: true},
		{name: "the server makes the node primary instead", answer: &hostproto.DatabaseNodeDirective{Epoch: 4, Role: primary},
			starts: "engine primary epoch=4 sync=0 primary=:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := fakeEngine{dir: t.TempDir()}
			engine.cannotFollow(t)
			h := startSupervisor(t)
			c := h.accept()
			c.configurePod(t, engine.pod(), "")
			h.nodeCall(t, "before it starts", anyReport).direct(follows(true))
			first := h.nodeCall(t, "that its engine asks to rebuild", asks)
			if r := first.report; r.GetEngineUp() || r.GetHeld().GetEpoch() != 3 || r.GetHeld().GetRebuild() {
				t.Fatalf("the report that asks to rebuild: %v", r)
			}
			first.fail()
			h.nodeCall(t, "the request again after a report that failed", asks).direct(follows(false))
			last := h.nodeCall(t, "the request again after an answer that does not let it", asks)
			if engine.rebuilt() {
				t.Fatal("the engine rebuilt before the server answered its request that it may")
			}
			last.direct(tc.answer)
			m, _ := c.until(t, engineStart(t))
			if got := m.GetOutput().GetData(); got != tc.starts {
				t.Fatalf("the engine started as %q, not %q", got, tc.starts)
			}
			if engine.rebuilt() != tc.rebuilt {
				t.Fatalf("the engine rebuilt: %t, want %t", engine.rebuilt(), tc.rebuilt)
			}
		})
	}
}
