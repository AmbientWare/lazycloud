package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func serviceRoot(t *testing.T, body string) (root, state string) {
	t.Helper()
	root = t.TempDir()
	state = filepath.Join(root, "state")
	for version, script := range map[string]string{
		"1": "echo 1 >>\"$LAZYCLOUD_AGENT_STATE_DIR/ran\"\n",
		"2": "echo 2 >>\"$LAZYCLOUD_AGENT_STATE_DIR/ran\"\n" + body,
	} {
		dir := filepath.Join(root, "releases", version)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "lazycloud-agent"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"current": "releases/2", "previous": "releases/1"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "update-trial"), []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, state
}

func start(t *testing.T, root, state string) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "sh", "agent-service.sh", "join", "--server=x")
	cmd.Env = append(os.Environ(), "LAZYCLOUD_AGENT_ROOT="+root, "LAZYCLOUD_AGENT_STATE_DIR="+state)
	out, err := cmd.CombinedOutput()
	t.Logf("start: %s (exit %v)", strings.TrimSpace(string(out)), err)
}

func readTrimmed(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func TestServiceWrapperRollsBackAReleaseThatNeverConnects(t *testing.T) {
	for name, c := range map[string]struct {
		release  string
		current  string
		rejected string
	}{
		"never connects": {release: "exit 1\n", current: "releases/1", rejected: "2"},
		"commits on its second start": {release: `
if [ "$(wc -l <"$LAZYCLOUD_AGENT_STATE_DIR/ran")" -ge 2 ]; then rm -f "$LAZYCLOUD_AGENT_STATE_DIR/update-trial"; exit 0; fi
exit 1
`, current: "releases/2"},
	} {
		t.Run(name, func(t *testing.T) {
			root, state := serviceRoot(t, c.release)
			for range 5 {
				start(t, root, state)
			}
			if target, _ := os.Readlink(filepath.Join(root, "current")); target != c.current {
				t.Fatalf("current links to %q, want %q", target, c.current)
			}
			if got := readTrimmed(t, filepath.Join(state, "update-rejected")); got != c.rejected {
				t.Fatalf("update-rejected is %q, want %q", got, c.rejected)
			}
			if _, err := os.Stat(filepath.Join(state, "update-trial")); !os.IsNotExist(err) {
				t.Fatalf("the trial marker outlived the trial: %v", err)
			}
		})
	}
}

func TestAnInstalledUpdateStartsAtOnceInTheAgentsProcessUnderTrial(t *testing.T) {
	if os.Getenv("LAZYCLOUD_TEST_UPDATED_AGENT") != "" {
		os.Exit(startInstalledRelease(slog.New(slog.DiscardHandler)))
	}
	root, state := serviceRoot(t, `echo $$ >"$LAZYCLOUD_AGENT_STATE_DIR/pid"`+"\n")
	wrapper, err := os.ReadFile(wrapperName)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, wrapperName), wrapper, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "LAZYCLOUD_TEST_UPDATED_AGENT=1", "LAZYCLOUD_AGENT_ROOT="+root, "LAZYCLOUD_AGENT_STATE_DIR="+state)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the updated agent exited %v: %s", err, out)
	}
	if got, want := readTrimmed(t, filepath.Join(state, "pid")), strconv.Itoa(cmd.Process.Pid); got != want {
		t.Fatalf("the installed release ran as process %q, want the agent's own %s", got, want)
	}
	if got := readTrimmed(t, filepath.Join(state, "update-trial")); got != "2\nstart" {
		t.Fatalf("the trial reads %q; the wrapper should have counted the start", got)
	}
}
