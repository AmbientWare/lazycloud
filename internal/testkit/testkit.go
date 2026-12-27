// Package testkit gives tests short socket directories, static builds, HTTP
// reads and waits on expected state.
package testkit

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	memregistry "github.com/google/go-containerregistry/pkg/registry"
)

// WaitLimit bounds a test's wait on expected state, far above any real wait.
const WaitLimit = 3 * time.Minute

// GoBuild compiles pkg to a static program at out.
func GoBuild(ctx context.Context, out, pkg string) error {
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", out, pkg) //nolint:gosec // the package and the output path come from the test
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("build %s: %w: %s", pkg, err, output)
	}
	return nil
}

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

// ImageRegistry serves an empty in-memory registry and returns its address.
func ImageRegistry(t testing.TB) string {
	t.Helper()
	server := httptest.NewServer(memregistry.New(memregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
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
