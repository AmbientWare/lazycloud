package agent

import (
	"crypto/rand"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fillState writes bytes no filesystem can store in fewer blocks.
func fillState(t *testing.T, state string, bytes int) {
	t.Helper()
	data := make([]byte, bytes)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, uuid.NewString()), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBuildCachesEvictLeastRecentlyUsedWorkspacesToTheLimit(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	caches := newBuildCaches(t.TempDir(), limit, slog.Default())
	use := func(workspace string, bytes int) string {
		t.Helper()
		state, err := caches.acquire(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		fillState(t, state, bytes)
		return state
	}
	oldest, running, recent := uuid.NewString(), uuid.NewString(), uuid.NewString()
	// Each release is a second later than the one before, whatever the
	// filesystem's timestamp granularity.
	used := time.Now()
	release := func(state string) {
		t.Helper()
		caches.release(t.Context(), state)
		used = used.Add(time.Second)
		if err := os.Chtimes(filepath.Dir(state), used, used); err != nil {
			t.Fatal(err)
		}
		caches.evict(t.Context())
	}
	kept := func(want map[string]bool) {
		t.Helper()
		for path, keep := range want {
			if _, err := os.Stat(path); (err == nil) != keep {
				t.Fatalf("%s kept=%v, want %v", path, err == nil, keep)
			}
		}
	}
	workspace := func(id string) string { return filepath.Join(caches.dir, id) }

	if _, err := caches.acquire(t.Context(), "../other"); err == nil {
		t.Fatal("a build that names no workspace id got a state")
	}
	ended, unscoped := use("", 1<<10), use("", 1<<10)
	release(ended)
	kept(map[string]bool{ended: false, unscoped: true})

	release(use(oldest, 500<<10))
	held := use(running, 500<<10)
	beside, err := caches.acquire(t.Context(), running)
	if err != nil {
		t.Fatal(err)
	}
	if beside == held {
		t.Fatalf("two running builds share the state %s", held)
	}
	release(use(recent, 300<<10))
	kept(map[string]bool{workspace(oldest): true})
	release(use(recent, 300<<10))
	kept(map[string]bool{workspace(oldest): false, workspace(running): true, workspace(recent): true})
	release(beside)
	release(held)
	kept(map[string]bool{workspace(running): true, workspace(recent): false})
	_, total, err := caches.measure()
	if err != nil {
		t.Fatal(err)
	}
	if total > limit {
		t.Fatalf("the caches hold %d bytes, more than the limit %d", total, limit)
	}
	if again, err := caches.acquire(t.Context(), running); err != nil || again != held {
		t.Fatalf("a build after an ended one holds %s (%v), want the workspace's state %s", again, err, held)
	}
}
