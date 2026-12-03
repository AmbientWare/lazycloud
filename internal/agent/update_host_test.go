//go:build hostruntime

package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/agent/agenttest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func cutOnce(t *testing.T, offer *hostproto.UpdateAgent) *hostproto.UpdateAgent {
	t.Helper()
	var cut atomic.Bool
	target, err := url.Parse(offer.GetUrl())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cut.CompareAndSwap(false, true) {
			w.Header().Set("Content-Length", "1024")
			_, _ = w.Write([]byte("cut"))
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return &hostproto.UpdateAgent{Version: offer.GetVersion(), Url: server.URL + "/release.tar.gz", Sha256: offer.GetSha256()}
}

func TestAgentUpdatesItselfAndCommitsTheRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	root := installRoot(t)
	if err := os.WriteFile(filepath.Join(e.stateDir, RejectedFile), []byte("0.9.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	running := func(version string) func(*Config) {
		return func(cfg *Config) {
			cfg.AgentRoot, cfg.Version = root, version
			cfg.Executable = filepath.Join(root, "releases", version, AgentExecutable)
		}
	}
	first := e.startAgent(running("1.0.0"))
	s := e.session()
	if !s.hello.GetUpdatable() || s.hello.GetRejectedVersion() != "0.9.0" || s.hello.GetAgentVersion() != "1.0.0" {
		t.Fatalf("hello %v", s.hello)
	}
	id := e.startReady(s, 1)

	s.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Update{Update: serveRelease(t, "0.9.0", agenttest.Release(t, "0.9.0"))}})
	s.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Update{Update: cutOnce(t, serveRelease(t, "2.0.0", agenttest.Release(t, "2.0.0")))}})
	if err := first.exited(t); !errors.Is(err, ErrUpdateInstalled) {
		t.Fatalf("Run returned %v", err)
	}
	if linkTarget(t, root, "current") != "releases/2.0.0" || linkTarget(t, root, "previous") != "releases/1.0.0" {
		t.Fatalf("current %q, previous %q", linkTarget(t, root, "current"), linkTarget(t, root, "previous"))
	}
	if got := readMarker(e.stateDir, TrialFile); got != "2.0.0" {
		t.Fatalf("trial marker %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "releases", "0.9.0")); !os.IsNotExist(err) {
		t.Fatal("the rejected release was installed")
	}

	if err := os.MkdirAll(filepath.Join(root, "releases", "0.5.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	onTrial := e.startAgent(running("2.0.0"), func(cfg *Config) { cfg.CommitAfter = time.Hour })
	s = e.session()
	if containers := s.hello.GetContainers(); len(containers) != 1 || containers[0].GetContainerId() != id || containers[0].GetPhase() == exited {
		t.Fatalf("the container did not survive the update: %v", containers)
	}
	prepare := prepareCommand()
	s.send(t, prepare)
	if ready := s.reserveReady(t, prepare.GetPrepareReserve().GetAttemptId()); !ready.GetUpdating() || ready.GetRefused() == "" {
		t.Fatalf("an agent on trial answered a reserve stop %v", ready)
	}
	onTrial.stop()
	e.startAgent(running("2.0.0"))
	e.session()
	testkit.Eventually(e.t, "the release commits", func() bool { return readMarker(e.stateDir, TrialFile) == "" })
	testkit.Eventually(e.t, "the stale release is pruned", func() bool {
		_, err := os.Stat(filepath.Join(root, "releases", "0.5.0"))
		return os.IsNotExist(err)
	})
	for _, version := range []string{"1.0.0", "2.0.0"} {
		if _, err := os.Stat(filepath.Join(root, "releases", version)); err != nil {
			t.Fatalf("release %s was pruned: %v", version, err)
		}
	}
}
