// Package testkit gives tests short socket directories and waits on
// expected state.
package testkit

import (
	"os"
	"testing"
	"time"
)

const waitLimit = 3 * time.Minute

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

// Eventually fails t unless ok holds within a limit far above any real wait.
func Eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	if !within(ok) {
		t.Fatalf("timed out waiting until %s", what)
	}
}

// Await returns the first value poll reports done within a limit far above
// any real wait, and fails t with the last value it saw otherwise.
func Await[T any](t testing.TB, what string, poll func() (T, bool)) T {
	t.Helper()
	var v T
	if !within(func() bool {
		var done bool
		v, done = poll()
		return done
	}) {
		t.Fatalf("timed out waiting until %s; last saw %+v", what, v)
	}
	return v
}

func within(ok func() bool) bool {
	deadline := time.Now().Add(waitLimit)
	for !ok() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}
