// Package testkit gives tests short socket directories, HTTP reads and waits
// on expected state.
package testkit

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// WaitLimit bounds a test's wait on expected state, far above any real wait.
const WaitLimit = 3 * time.Minute

// ShortDir is a directory removed when the test ends, short enough to hold
// Unix sockets, which a test's own directory may not be.
func ShortDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// Listen opens a TCP listener on a free loopback port.
func Listen(t testing.TB) net.Listener {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// FreeAddr is a loopback address nothing listens on.
func FreeAddr(t testing.TB) string {
	t.Helper()
	l := Listen(t)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return l.Addr().String()
}

// Get reads url with the given request headers and returns the response's
// status, body and headers.
func Get(t testing.TB, url string, header http.Header) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body, resp.Header
}

// Eventually fails t unless ok holds within a limit far above any real wait.
func Eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	EventuallyWithin(t, WaitLimit, what, ok)
}

// EventuallyWithin is Eventually for a wait whose real duration can exceed
// WaitLimit; limit stays far above that duration.
func EventuallyWithin(t testing.TB, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	if !within(limit, ok) {
		t.Fatalf("timed out waiting until %s", what)
	}
}

// Await returns the first value poll reports done within a limit far above
// any real wait, and fails t with the last value it saw otherwise.
func Await[T any](t testing.TB, what string, poll func() (T, bool)) T {
	t.Helper()
	var v T
	if !within(WaitLimit, func() bool {
		var done bool
		v, done = poll()
		return done
	}) {
		t.Fatalf("timed out waiting until %s; last saw %+v", what, v)
	}
	return v
}

func within(limit time.Duration, ok func() bool) bool {
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// Docker runs the docker CLI and returns what it printed, trimmed. It
// outlives t's context so a cleanup can call it.
func Docker(t testing.TB, args ...string) (string, error) {
	t.Helper()
	return DockerWithInput(t, "", args...)
}

// DockerWithInput is Docker with stdin as the command's standard input.
func DockerWithInput(t testing.TB, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), WaitLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // Tests name the docker arguments.
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// MustDocker is Docker that fails t when the command does.
func MustDocker(t testing.TB, args ...string) string {
	t.Helper()
	out, err := Docker(t, args...)
	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return out
}

// HaveImage pulls a public image the Docker daemon lacks. A pull the
// registry refuses for its rate limit is tried again, because runners share
// an address with other projects.
func HaveImage(t testing.TB, image string) {
	t.Helper()
	if _, err := Docker(t, "image", "inspect", image); err == nil {
		return
	}
	wait := 2 * time.Second
	for {
		out, err := Docker(t, "pull", image)
		if err == nil {
			return
		}
		if !strings.Contains(out, "toomanyrequests") || wait > 32*time.Second {
			t.Fatalf("docker pull %s: %v: %s", image, err, out)
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("docker pull %s: %v: %s", image, err, out)
		case <-time.After(wait):
		}
		wait *= 2
	}
}
