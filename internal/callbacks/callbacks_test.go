package callbacks

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
)

type received struct {
	header http.Header
	body   []byte
}

type target struct {
	mu       sync.Mutex
	statuses []int
	got      []received
}

func (s *target) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.got = append(s.got, received{header: r.Header.Clone(), body: body})
	status := http.StatusNoContent
	if len(s.statuses) > 0 {
		status, s.statuses = s.statuses[0], s.statuses[1:]
	}
	s.mu.Unlock()
	w.WriteHeader(status)
}

func (s *target) requests() []received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]received(nil), s.got...)
}

func callback(t *testing.T, pool *pgxpool.Pool, workspace, url string) (identity.WorkspaceID, uuid.UUID) {
	t.Helper()
	var ws, task uuid.UUID
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ($2) returning id),
     app as (insert into apps (workspace_id, name, state) select id, 'app', 'active' from ws returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{}'::jsonb, sha256('spec'), sha256('src') from wl returning id, workload_id),
     task as (insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, finished_at)
              select ws.id, rel.workload_id, rel.id, 'succeeded', 1, 3, now() from ws, rel returning id),
     result as (insert into task_results (task_id, encoding, data) select id, 'json', '{"total": 3}' from task),
     cb as (insert into task_callbacks (task_id, workspace_id, url, event, attempt, max_attempts)
            select task.id, ws.id, $1, 'succeeded', 1, 3 from task, ws)
select ws.id, task.id from ws, task`, url, workspace).Scan(&ws, &task)
	if err != nil {
		t.Fatal(err)
	}
	return identity.WorkspaceID(ws), task
}

func state(t *testing.T, pool *pgxpool.Pool) (string, int) {
	t.Helper()
	var s string
	var n int
	if err := pool.QueryRow(t.Context(), "select state, deliveries from task_callbacks").Scan(&s, &n); err != nil {
		t.Fatal(err)
	}
	return s, n
}

func newCallbacks(t *testing.T, pool *pgxpool.Pool, vault *secrets.Secrets, allowPrivate bool) *Callbacks {
	t.Helper()
	config := DefaultCallbackConfig()
	config.AllowPrivateTargets = allowPrivate
	config.RetryDelays = [callbackAttempts - 1]time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	c, err := NewCallbacks(pool, vault, config, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCallbacksRefuseRetryDelaysThatAreNotPositive(t *testing.T) {
	t.Parallel()
	for _, delays := range [][callbackAttempts - 1]time.Duration{{}, {time.Second, -time.Second}} {
		config := DefaultCallbackConfig()
		config.RetryDelays = delays
		if _, err := NewCallbacks(nil, nil, config, slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("retry delays %v were accepted", delays)
		}
	}
}

func deliverUntil(t *testing.T, c *Callbacks, done func() bool) {
	t.Helper()
	for {
		if _, err := c.Deliver(t.Context()); err != nil {
			t.Fatal(err)
		}
		if done() {
			return
		}
		next, ok, err := c.NextDue(t.Context())
		if err != nil || !ok {
			t.Fatalf("nothing is pending before the deliveries finished: %v", err)
		}
		select {
		case <-time.After(time.Until(next)):
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}

func settled(t *testing.T, pool *pgxpool.Pool) func() bool {
	return func() bool {
		s, _ := state(t, pool)
		return s != "pending"
	}
}

func TestCallbackIsSignedAndRetriedUntilDelivered(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	vault := secretstest.New(t, pool)
	srv := &target{statuses: []int{http.StatusServiceUnavailable, http.StatusTooManyRequests}}
	server := httptest.NewServer(srv)
	defer server.Close()
	ws, task := callback(t, pool, "acme", server.URL+"/hooks")
	c := newCallbacks(t, pool, vault, true)

	deliverUntil(t, c, settled(t, pool))

	if s, n := state(t, pool); s != "delivered" || n != 3 {
		t.Fatalf("callback %s after %d deliveries", s, n)
	}
	got := srv.requests()
	key, err := vault.SigningKey(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	last := got[len(got)-1]
	if want := Sign(key, last.body, last.header.Get("X-Task-Timestamp")); last.header.Get("X-Task-Signature") != want {
		t.Fatal("the signature does not verify with the workspace signing key")
	}
	if last.header.Get("X-Task-ID") != task.String() || last.header.Get("X-Task-Status") != "succeeded" ||
		last.header.Get("X-Task-Attempt") != "1" || last.header.Get("Idempotency-Key") != got[0].header.Get("Idempotency-Key") {
		t.Fatalf("headers %v", last.header)
	}
	var body map[string]any
	if err := json.Unmarshal(last.body, &body); err != nil {
		t.Fatal(err)
	}
	data, _ := body["data"].(map[string]any)
	if body["status"] != "succeeded" || body["retry_scheduled"] != false || data["encoding"] != "json" {
		t.Fatalf("body %s", last.body)
	}
}

func TestCallbackGivesUpOnRejectionAndAfterThreeAttempts(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	srv := &target{statuses: []int{http.StatusBadRequest}}
	server := httptest.NewServer(srv)
	defer server.Close()
	callback(t, pool, "acme", server.URL)
	c := newCallbacks(t, pool, secretstest.New(t, pool), true)
	deliverUntil(t, c, settled(t, pool))
	if s, n := state(t, pool); s != "failed" || n != 1 {
		t.Fatalf("a rejected callback is %s after %d deliveries", s, n)
	}

	busy := dbtest.New(t)
	always := &target{statuses: []int{500, 500, 500, 500}}
	server2 := httptest.NewServer(always)
	defer server2.Close()
	callback(t, busy, "acme", server2.URL)
	deliverUntil(t, newCallbacks(t, busy, secretstest.New(t, busy), true), settled(t, busy))
	if s, n := state(t, busy); s != "failed" || n != 3 || len(always.requests()) != 3 {
		t.Fatalf("a failing target got %d requests; callback %s after %d", len(always.requests()), s, n)
	}
}

func TestCallbacksNeverReachPrivateAddresses(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	srv := &target{}
	server := httptest.NewServer(srv)
	defer server.Close()
	callback(t, pool, "acme", server.URL)
	c := newCallbacks(t, pool, secretstest.New(t, pool), false)
	deliverUntil(t, c, settled(t, pool))
	var lastError string
	if err := pool.QueryRow(t.Context(), "select last_error from task_callbacks").Scan(&lastError); err != nil {
		t.Fatal(err)
	}
	if s, n := state(t, pool); s != "failed" || n != 1 || len(srv.requests()) != 0 {
		t.Fatalf("a loopback target: %s after %d, %d requests (%s)", s, n, len(srv.requests()), lastError)
	}
}

func TestALargeResultIsLeftOutOfTheCallback(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	srv := &target{}
	server := httptest.NewServer(srv)
	defer server.Close()
	_, task := callback(t, pool, "acme", server.URL)
	big := `"` + strings.Repeat("x", maxCallbackResultBytes) + `"`
	if _, err := pool.Exec(t.Context(), "update task_results set data = $1 where task_id = $2", []byte(big), task); err != nil {
		t.Fatal(err)
	}
	deliverUntil(t, newCallbacks(t, pool, secretstest.New(t, pool), true), settled(t, pool))
	got := srv.requests()
	var body map[string]any
	if err := json.Unmarshal(got[0].body, &body); err != nil {
		t.Fatal(err)
	}
	if body["data"] != nil || body["data_omitted"] != true || len(got[0].body) > 4096 {
		t.Fatalf("a callback for a large result: %d bytes, data_omitted %v", len(got[0].body), body["data_omitted"])
	}
}

func TestAFloodFromOneWorkspaceDoesNotDelayAnother(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	vault := secretstest.New(t, pool)
	var mu sync.Mutex
	var order []string
	firstWave := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		order = append(order, r.Header.Get("X-Task-ID"))
		if len(order) == deliveryConcurrency {
			close(firstWave)
		}
		mu.Unlock()
		select {
		case <-firstWave:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	_, flooded := callback(t, pool, "flooded", server.URL)
	const flood = 2 * deliveryConcurrency
	if _, err := pool.Exec(t.Context(), `
insert into task_callbacks (task_id, workspace_id, url, event, attempt, max_attempts, next_attempt_at)
select c.task_id, c.workspace_id, c.url, 'retry', n, 400, now() - interval '1 hour'
from task_callbacks c, generate_series(2, $1::int + 1) n;
`, flood); err != nil {
		t.Fatal(err)
	}
	_, other := callback(t, pool, "other", server.URL)
	c := newCallbacks(t, pool, vault, true)

	sent, err := c.Deliver(t.Context())
	if err != nil || sent != flood+2 {
		t.Fatalf("delivered %d (%v); want %d", sent, err, flood+2)
	}
	position := slices.Index(order, other.String())
	if position < 0 || position >= deliveryConcurrency {
		t.Fatalf("the other workspace's callback went out %dth of %d, behind the flood of %s", position+1, len(order), flooded)
	}
}
