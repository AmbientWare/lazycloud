//go:build hostruntime

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/agent/agenttest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const installScript = "../../internal/compute/install.sh"

func gateway(t *testing.T, version string, archive []byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/install/agent/"+version+"/linux/amd64" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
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

func unitState(t *testing.T, unit string) map[string]string {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "systemctl", "show", unit, "-p", "ActiveState", "-p", "Result", "-p", "UnitFileState").Output()
	if err != nil {
		t.Fatalf("show %s: %v", unit, err)
	}
	state := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			state[key] = value
		}
	}
	return state
}

func TestARemovedMachinesAgentServiceEndsCleanAndDisabled(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("installing a unit needs root")
	}
	if info, err := os.Stat("/run/systemd/system"); err != nil || !info.IsDir() {
		t.Fatal("systemd does not run here")
	}
	for name, c := range map[string]struct {
		exit                 int
		active, result, file string
	}{
		"removed": {exit: exitRemoved, active: "inactive", result: "success", file: "disabled"},
		"refused": {exit: exitStopped, active: "failed", result: "exit-code", file: "enabled"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/run", "lazycloud-agent-test-")
			if err != nil {
				t.Fatal(err)
			}
			unit := filepath.Base(dir) + ".service"
			installed := filepath.Join(systemdUnits, unit)
			t.Cleanup(func() {
				_ = systemctl(io.Discard, []string{"disable", unit})
				_ = os.Remove(installed)
				_ = systemctl(io.Discard, []string{"daemon-reload"})
				_ = systemctl(io.Discard, []string{"reset-failed", unit})
				_ = os.RemoveAll(dir)
			})
			wrapper := filepath.Join(dir, "agent.sh")
			if err := os.WriteFile(wrapper, []byte("exit "+strconv.Itoa(c.exit)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(installed, []byte(renderUnit(dir, dir, wrapper, []string{"join"})), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := systemctl(os.Stderr, []string{"daemon-reload"}, []string{"enable", unit}, []string{"start", unit}); err != nil {
				t.Fatal(err)
			}
			var state map[string]string
			testkit.Eventually(t, "the agent's unit settles", func() bool {
				state = unitState(t, unit)
				return state["ActiveState"] == "inactive" || state["ActiveState"] == "failed"
			})
			if state["ActiveState"] != c.active || state["Result"] != c.result || state["UnitFileState"] != c.file {
				t.Fatalf("an agent that exited %d left its unit %v, want %s, %s and %s", c.exit, state, c.active, c.result, c.file)
			}
		})
	}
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
	sum = sha256.Sum256(archive)
	url = gateway(t, "1.3.0", archive)
	if out, err := runInstall(t, home, "--gateway", url, "--server", "127.0.0.1:1", "--cloud-host-id", "h-1", "--state-dir", state,
		"--agent-version", "1.3.0", "--agent-sha256", hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("second install failed: %v\n%s", err, out)
	}
	if target, _ := os.Readlink(filepath.Join(root, "current")); target != "releases/1.3.0" {
		t.Fatalf("current links to %q", target)
	}
	if target, _ := os.Readlink(filepath.Join(root, "previous")); target != "releases/1.2.3" {
		t.Fatalf("previous links to %q", target)
	}
}
