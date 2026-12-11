package compute_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// install runs install.sh as an unprivileged user on a Linux host of the
// given `uname -m`, and reports its output and whether it asked the gateway
// for anything.
func install(t *testing.T, machine string, args ...string) (output string, downloaded bool) {
	t.Helper()
	bin := t.TempDir()
	asked := filepath.Join(bin, "asked")
	fakes := map[string]string{
		"uname": `case "$1" in -s) echo Linux ;; -m) echo ` + machine + ` ;; esac`,
		"id":    `echo 1000`,
		"curl":  `: > ` + asked + `; exit 22`,
		"wget":  `: > ` + asked + `; exit 8`,
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	args = append([]string{"install.sh", "--gateway", "http://gateway.invalid", "--server", "s:1", "--join-token", "t"}, args...)
	cmd := exec.CommandContext(context.Background(), "sh", args...)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("an unprivileged install succeeded:\n%s", out)
	}
	_, statErr := os.Stat(asked)
	return string(out), statErr == nil
}

const needsRoot = "joining requires root"

func TestTheInstallerDownloadsNothingForAHostTheReleaseHasNoBuildFor(t *testing.T) {
	t.Parallel()
	amd64, arm64 := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for name, c := range map[string]struct {
		machine string
		args    []string
		want    string
	}{
		"an arm64 host and an amd64-only release": {
			"aarch64", []string{"--agent-version", "1.2.3", "--agent-amd64-sha256", amd64},
			"lazycloud-agent 1.2.3 has no build for linux/arm64",
		},
		"an amd64 host and an arm64-only release": {
			"x86_64", []string{"--agent-version", "1.2.3", "--agent-arm64-sha256", arm64},
			"lazycloud-agent 1.2.3 has no build for linux/amd64",
		},
		"a version with no digest": {"aarch64", []string{"--agent-version", "1.2.3"}, "lazycloud-agent 1.2.3 has no build for linux/arm64"},
		"no published release":     {"aarch64", nil, "no agent release is published"},
		"an arm64 host is checked against the arm64 digest": {
			"aarch64", []string{"--agent-version", "1.2.3", "--agent-amd64-sha256", amd64, "--agent-arm64-sha256", "tampered"},
			"the SHA-256 digest for linux/arm64 must be 64 lowercase hex characters",
		},
		"an amd64 host is checked against the amd64 digest": {
			"x86_64", []string{"--agent-version", "1.2.3", "--agent-amd64-sha256", "tampered", "--agent-arm64-sha256", arm64},
			"the SHA-256 digest for linux/amd64 must be 64 lowercase hex characters",
		},
		"an arm64 host with an arm64 digest goes on to install": {
			"aarch64", []string{"--agent-version", "1.2.3", "--agent-amd64-sha256", amd64, "--agent-arm64-sha256", arm64}, needsRoot,
		},
		"an amd64 host with an amd64 digest goes on to install": {
			"x86_64", []string{"--agent-version", "1.2.3", "--agent-amd64-sha256", amd64, "--agent-arm64-sha256", arm64}, needsRoot,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, downloaded := install(t, c.machine, c.args...)
			if !strings.Contains(out, c.want) {
				t.Errorf("the installer said %q, want %q", strings.TrimSpace(out), c.want)
			}
			if downloaded {
				t.Errorf("the installer asked the gateway for a download:\n%s", out)
			}
		})
	}
}
