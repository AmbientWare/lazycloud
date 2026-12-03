package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/agent/agenttest"
)

const installScript = "../../internal/compute/install.sh"

func gateway(t *testing.T, version string, archive []byte, requests *atomic.Int32) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests != nil {
			requests.Add(1)
		}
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

func TestInstallScriptRefusesToJoinWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as a user")
	}
	var requests atomic.Int32
	url := gateway(t, "1.2.3", agenttest.Release(t, "1.2.3"), &requests)
	for _, mode := range []string{"--foreground", "--background"} {
		out, err := runInstall(t, t.TempDir(), "--gateway", url, "--server", "s:1", "--join-token", "t", mode)
		if err == nil || !strings.Contains(out, "error: joining requires root: the agent installs its snapshotter and reconfigures Docker; rerun with sudo") {
			t.Fatalf("%s without root: %v\n%s", mode, err, out)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("a refused join made %d requests", n)
	}
}

func TestInstallScriptRefusesBadInput(t *testing.T) {
	archive := agenttest.Release(t, "1.2.3")
	url := gateway(t, "1.2.3", archive, nil)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"two credentials", []string{"--gateway", url, "--server", "s:1", "--join-token", "t", "--cloud-host-id", "h"}, "error: --join-token and --cloud-host-id cannot be combined"},
		{"no server", []string{"--gateway", url, "--join-token", "t"}, "error: --server is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := runInstall(t, t.TempDir(), c.args...)
			if err == nil || !strings.Contains(out, c.want) {
				t.Fatalf("got %v:\n%s\nwant %q", err, out, c.want)
			}
		})
	}
}
