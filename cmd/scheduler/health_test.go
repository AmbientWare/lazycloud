package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// A loop that stops finishing passes fails /healthz and /readyz. Progress
// within a pass is a heartbeat, and a pass cut off at its deadline counts
// as finished, so slow work never stalls a loop into a restart.
func TestHeartbeatsReportStalledLoops(t *testing.T) {
	t.Parallel()
	beats := newHeartbeats(func() bool { return true })
	beats.passTimeout = 50 * time.Millisecond
	deletion := beats.track("deletion", time.Second, func(ctx context.Context) bool {
		progressed(ctx)
		if _, stalled := beats.check(time.Now()); slices.Contains(stalled, "deletion") {
			t.Error("progress within a pass was not a heartbeat")
		}
		<-ctx.Done()
		return false
	})
	beats.track("planning", time.Second, func(context.Context) bool { return false })

	if starting, stalled := beats.check(time.Now()); len(stalled) != 0 || len(starting) != 2 {
		t.Fatalf("starting %v stalled %v, want both loops starting", starting, stalled)
	}
	beats.rebase(time.Now().Add(-time.Hour))
	if _, stalled := beats.check(time.Now()); len(stalled) != 2 {
		t.Fatalf("stalled %v, want both loops", stalled)
	}
	deletion(t.Context())
	if starting, stalled := beats.check(time.Now()); len(starting) != 0 || !slices.Equal(stalled, []string{"planning"}) {
		t.Fatalf("starting %v stalled %v, want only planning stalled after the deletion pass", starting, stalled)
	}
}

func testTicks() ticks {
	t := productionTicks()
	t.tick = 100 * time.Millisecond
	t.leaderCheck = 50 * time.Millisecond
	t.hostLoss, t.fleet, t.email, t.payments = 500*time.Millisecond, 500*time.Millisecond, 500*time.Millisecond, 500*time.Millisecond
	t.deletion = 200 * time.Millisecond
	return t
}

func holdLeadership(t *testing.T, pool *pgxpool.Pool) (release func()) {
	t.Helper()
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), "select pg_advisory_lock(hashtextextended($1, 0))", leaderLock); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := conn.Exec(t.Context(), "select pg_advisory_unlock(hashtextextended($1, 0))", leaderLock); err != nil {
			t.Fatal(err)
		}
		conn.Release()
	}
}

func schedulerEnv(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	key := secretstest.KeyFile(t)
	store := storagetest.Config(t)
	for name, value := range map[string]string{
		"LAZYCLOUD_DATABASE_URL":                   pool.Config().ConnString(),
		"LAZYCLOUD_SECRETS_KEY_FILE":               key,
		"LAZYCLOUD_OBJECT_STORE_ENDPOINT":          store.Endpoint,
		"LAZYCLOUD_OBJECT_STORE_REGION":            store.Region,
		"LAZYCLOUD_OBJECT_STORE_BUCKET":            store.Bucket,
		"LAZYCLOUD_OBJECT_STORE_LAYER_BUCKET":      store.LayerBucket,
		"LAZYCLOUD_OBJECT_STORE_ACCESS_KEY_ID":     store.AccessKeyID,
		"LAZYCLOUD_OBJECT_STORE_SECRET_ACCESS_KEY": store.SecretAccessKey,
		"LAZYCLOUD_WORKSPACE_BUCKET_PROVIDER":      string(store.Workspaces.Provider),
		"LAZYCLOUD_WORKSPACE_BUCKET_PREFIX":        store.Workspaces.Prefix,
		"LAZYCLOUD_FLEET_ACCOUNT_ID":               store.Workspaces.AccountID,
		"LAZYCLOUD_GARAGE_ADMIN_URL":               store.Workspaces.GarageAdminURL,
		"LAZYCLOUD_GARAGE_ADMIN_TOKEN":             store.Workspaces.GarageAdminToken,
		"LAZYCLOUD_RESEND_API_KEY":                 "",
		"LAZYCLOUD_IMAGE_REGISTRY":                 "127.0.0.1:5000",
	} {
		t.Setenv(name, value)
	}
}

type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

type scheduler struct {
	metrics string
	stop    func()
}

// runScheduler starts a scheduler on ports the kernel picks and returns once
// it is ready.
func runScheduler(t *testing.T, ticks ticks) scheduler {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Setenv("LAZYCLOUD_HEALTH_ADDR", "127.0.0.1:0")
	t.Setenv("LAZYCLOUD_METRICS_ADDR", "127.0.0.1:0")
	var logs logBuffer
	done := make(chan error, 1)
	go func() { done <- run(ctx, slog.New(slog.NewJSONHandler(&logs, nil)), ticks) }()
	addrs := map[string]string{}
	testkit.Await(t, "the scheduler is ready", func() (string, bool) {
		select {
		case err := <-done:
			t.Fatalf("the scheduler stopped before it was ready: %v\n%s", err, logs.String())
		default:
		}
		for line := range strings.Lines(logs.String()) {
			var entry struct {
				Msg  string `json:"msg"`
				Addr string `json:"addr"`
			}
			if json.Unmarshal([]byte(line), &entry) == nil && entry.Addr != "" {
				addrs[entry.Msg] = "http://" + entry.Addr
			}
		}
		health, metrics := addrs["serving health"], addrs["serving metrics"]
		if health == "" || metrics == "" {
			return logs.String(), false
		}
		status, body, _ := testkit.Get(t, health+"/readyz", nil)
		return string(body), status == http.StatusOK
	})
	return scheduler{metrics: addrs["serving metrics"] + "/metrics", stop: func() {
		t.Helper()
		cancel()
		err := testkit.Await(t, "the scheduler stops", func() (error, bool) {
			select {
			case err := <-done:
				return err, true
			default:
				return nil, false
			}
		})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	}}
}
