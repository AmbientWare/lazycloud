//go:build hostruntime

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/agent/agenttest"
)

const installScript = "../../internal/compute/install.sh"

func gateway(t *testing.T, version string, archive []byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/install/agent/" + version + "/linux/amd64", "/install/agent/linux/amd64":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func runInstall(t *testing.T, home string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "sh", append([]string{installScript}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestInstallScriptInstallsAReleaseAndRunsTheAgent(t *testing.T) {
	if out, err := exec.CommandContext(context.Background(), "uname", "-m").Output(); err != nil || strings.TrimSpace(string(out)) != "x86_64" {
		t.Skip("the fake gateway serves linux/amd64")
	}
	root := "/opt/lazycloud/agent"
	if os.Geteuid() != 0 {
		t.Skip("joining needs root")
	}
	if _, err := os.Stat(filepath.Dir(root)); err == nil {
		t.Skipf("%s exists; this test installs only where nothing is", filepath.Dir(root))
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(root)) })
	archive := agenttest.Release(t, "1.2.3")
	sum := sha256.Sum256(archive)
	url := gateway(t, "1.2.3", archive)
	home := t.TempDir()
	state := filepath.Join(home, "state")

	if out, err := runInstall(t, home, "--gateway", url, "--server", "s:1", "--join-token", "t", "--state-dir", state,
		"--agent-version", "1.2.3", "--agent-sha256", strings.Repeat("0", 64)); err == nil {
		t.Fatalf("a release of another digest installs:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(root, "current")); !os.IsNotExist(err) {
		t.Fatalf("a release of another digest became current: %v", err)
	}
	out, err := runInstall(t, home, "--gateway", url+"/", "--server", "127.0.0.1:1", "--join-token", "lc_join_x", "--state-dir", state,
		"--agent-version", "1.2.3", "--agent-sha256", hex.EncodeToString(sum[:]), "--max-gpus", "1", "--hostname", "gpu box")
	t.Log(out)
	if err != nil {
		t.Fatalf("install failed: %v", err)
	}
	if target, _ := os.Readlink(filepath.Join(root, "current")); target != "releases/1.2.3" {
		t.Fatalf("current links to %q", target)
	}
	args, err := os.ReadFile(filepath.Join(home, "agent-args"))
	if err != nil {
		t.Fatalf("the agent did not run: %v", err)
	}
	want := strings.Join([]string{
		"install-snapshotter",
		"join", "--server", "127.0.0.1:1", "--state-dir", state,
		"--join-token", "lc_join_x", "--max-gpus", "1", "--hostname", "gpu box",
		"--runtime-dir", filepath.Join(root, "current", "runtime"), "--supervisor", filepath.Join(root, "current", "supervisor"),
	}, "\n") + "\n"
	if string(args) != want {
		t.Fatalf("agent arguments:\n%s\nwant:\n%s", args, want)
	}

	archive = agenttest.Release(t, "1.3.0")
	url = gateway(t, "", archive)
	if out, err := runInstall(t, home, "--gateway", url, "--server", "127.0.0.1:1", "--cloud-host-id", "h-1", "--state-dir", state); err != nil {
		t.Fatalf("second install failed: %v\n%s", err, out)
	}
	if target, _ := os.Readlink(filepath.Join(root, "current")); target != "releases/1.3.0" {
		t.Fatalf("current links to %q", target)
	}
	if target, _ := os.Readlink(filepath.Join(root, "previous")); target != "releases/1.2.3" {
		t.Fatalf("previous links to %q", target)
	}
}
