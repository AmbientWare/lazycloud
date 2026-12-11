package storage_test

import (
	"bytes"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	. "github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

type fixture struct {
	t       testing.TB
	pool    *pgxpool.Pool
	storage *Storage
	cfg     Config
	bucket  string
	ws      identity.WorkspaceID
	release uuid.UUID
	host    compute.HostID
}

func newFixture(t testing.TB, spec string) *fixture {
	t.Helper()
	pool := dbtest.New(t)
	f := &fixture{t: t, pool: pool}
	f.cfg = withLinks(t, func() *Storage { return f.storage })
	f.storage, f.bucket = NewStorage(pool, f.cfg, compute.NewCompute(pool, nil, compute.Config{})), f.cfg.Bucket
	f.ws = f.workspace("ws-" + uuid.NewString()[:8])
	var app, workload uuid.UUID
	app = dbtest.One[uuid.UUID](f.t, f.pool, `insert into apps (workspace_id, name, state) values ($1, 'app', 'active') returning id`, uuid.UUID(f.ws))
	workload = dbtest.One[uuid.UUID](f.t, f.pool, `insert into workloads (app_id, kind, name, desired_state) values ($1, 'function', 'fn', 'active') returning id`, app)
	digest := make([]byte, 32)
	_, _ = rand.Read(digest)
	f.release = dbtest.One[uuid.UUID](f.t, f.pool, `insert into releases (workload_id, version, spec, spec_digest, source_sha256) values ($1, 1, $2, $3, $3) returning id`, workload, spec, digest)
	if _, err := pool.Exec(t.Context(), `update workloads set active_release_id = $1 where id = $2`, f.release, workload); err != nil {
		t.Fatal(err)
	}
	host := dbtest.One[uuid.UUID](f.t, f.pool, `insert into hosts (name, token_hash, state, cpu_millis, memory_bytes) values ('h', $1, 'online', 1000, 1000) returning id`, digest)
	f.host = compute.HostID(host)
	return f
}

func (f *fixture) workspace(name string) identity.WorkspaceID {
	f.t.Helper()
	id := dbtest.NewWorkspace(f.t, f.pool, name)
	dbtest.OwnWorkspaces(f.t, f.pool)
	return identity.WorkspaceID(id)
}

func (f *fixture) container() uuid.UUID {
	f.t.Helper()
	id := dbtest.One[uuid.UUID](f.t, f.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
		values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1000) returning id`, uuid.UUID(f.ws), f.release, uuid.UUID(f.host))
	return id
}

func (f *fixture) stop(container uuid.UUID, reason string) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `update containers set state = 'stopped', stop_reason = $2, stopped_at = now() where id = $1`, container, reason); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) task() uuid.UUID {
	f.t.Helper()
	id := dbtest.One[uuid.UUID](f.t, f.pool, `insert into tasks (workspace_id, workload_id, release_id, status, max_attempts)
		select $1, workload_id, id, 'running', 1 from releases where id = $2 returning id`, uuid.UUID(f.ws), f.release)
	return id
}

// meter runs one metering pass, which is what bills a deleted source to
// its end so storage may remove its row.
func meter(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := billing.NewBilling(pool, billing.Config{SessionPool: pool}, slog.New(slog.DiscardHandler)).Meter(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func send(t *testing.T, url string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get("ETag")
}

func withLinks(t testing.TB, store func() *Storage) Config {
	t.Helper()
	links := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		url, err := store().OpenLink(r.Context(), r.URL.Path[len("/v1/links/"):], r.Method == http.MethodHead)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Redirect(w, r, url, http.StatusFound)
	}))
	t.Cleanup(links.Close)
	cfg := storagetest.Config(t)
	cfg.Links = Links{URL: links.URL + "/v1/links/", Key: []byte("download links of the storage tests")}
	return cfg
}
