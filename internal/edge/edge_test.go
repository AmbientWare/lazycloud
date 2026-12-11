package edge

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const testFailureCheck = 200 * time.Millisecond

func newTestEdge(t *testing.T, pool *pgxpool.Pool) *Edge {
	t.Helper()
	return newTestEdgeConfig(t, pool, Config{RequestFlush: RequestFlush, MissReloadInterval: MissReloadInterval})
}

func newTestEdgeConfig(t *testing.T, pool *pgxpool.Pool, cfg Config) *Edge {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	cfg.URL, cfg.SessionPool, cfg.FailureCheckInterval = "http://lazycloud.localhost:8082", pool, testFailureCheck
	if cfg.PodTicketKey == nil {
		var err error
		if _, cfg.PodTicketKey, err = ed25519.GenerateKey(nil); err != nil {
			t.Fatal(err)
		}
	}
	e, err := NewEdge(pool, identity.NewIdentity(pool, identity.Config{PublicURL: "http://127.0.0.1"}),
		execution.NewExecution(pool), database.NewListener(pool, logger), cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// answeringStream is one host stream whose agent answers 200 and reports
// the container each request was sent to.
type answeringStream struct {
	grpc.ServerStream
	ctx      context.Context
	heads    chan<- string
	answered int
}

func (s *answeringStream) Context() context.Context { return s.ctx }

func (s *answeringStream) Send(down *hostproto.ForwardDown) error {
	if head := down.GetHead(); head != nil {
		s.heads <- head.GetContainerId()
	}
	return nil
}

func (s *answeringStream) Recv() (*hostproto.ForwardUp, error) {
	s.answered++
	switch s.answered {
	case 1:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: http.StatusOK}}}, nil
	case 2:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}, nil
	}
	return nil, io.EOF
}

// connectHost keeps one answering stream of host parked at the edge and
// returns the containers its requests were sent to.
func connectHost(t *testing.T, e *Edge, host uuid.UUID) <-chan string {
	t.Helper()
	heads := make(chan string, 16)
	parkStreams(t, e, host, func(ctx context.Context) hostproto.HostData_ForwardServer {
		return &answeringStream{ctx: ctx, heads: heads}
	})
	return heads
}

// parkStreams keeps one stream of host from next parked at the edge.
// parkStreams keeps one stream of host parked at e, each made by next. A
// stream's context ends when the edge ends its call, as a gRPC stream's
// does.
func parkStreams(t *testing.T, e *Edge, host uuid.UUID, next func(context.Context) hostproto.HostData_ForwardServer) {
	t.Helper()
	s := e.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(host), true })
	done := make(chan struct{})
	go func() {
		defer close(done)
		for t.Context().Err() == nil {
			ctx, cancel := context.WithCancel(t.Context())
			_ = s.Forward(next(ctx))
			cancel()
		}
	}()
	t.Cleanup(func() { <-done })
	testkit.Eventually(t, "the host parks a stream", func() bool { return e.hosts.connected(host) })
}

// restartingStream is one host stream of an agent that refuses its
// containers as not running until back, as while it restarts, then answers.
type restartingStream struct {
	answeringStream
	back time.Time
}

func (s *restartingStream) Recv() (*hostproto.ForwardUp, error) {
	if s.answered == 0 && time.Now().Before(s.back) {
		s.answered = 2
		return hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the container does not serve HTTP on this host"), nil
	}
	return s.answeringStream.Recv()
}

// routedWorkload inserts an ASGI workload answering on subdomain with
// releases v1 and v2, version active as its active release and one ready
// container of version ready on host, and returns that container.
func routedWorkload(t *testing.T, pool *pgxpool.Pool, host uuid.UUID, subdomain string, active, ready int) uuid.UUID {
	t.Helper()
	var workload, container uuid.UUID
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ($1) returning id),
     a as (insert into apps (workspace_id, name, state) select id, 'shop', 'active' from ws returning id),
     w as (insert into workloads (app_id, kind, name, desired_state) select id, 'asgi', 'web', 'active' from a returning id),
     rt as (insert into http_routes (workload_id, subdomain) select id, $1 from w),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select w.id, v, '{"authorized": false}'::jsonb, sha256(v::text::bytea), sha256('src') from w, generate_series(1, 2) v
           returning id, version, workload_id),
     c as (insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
           select ws.id, r.id, r.workload_id, 'ready', $2, now(), 1, 1000, 1 << 28 from ws, r where r.version = $3 returning id)
select w.id, c.id from w, c`, subdomain, host, ready).Scan(&workload, &container)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `
update workloads set active_release_id = (select id from releases where workload_id = $1 and version = $2) where id = $1`, workload, active); err != nil {
		t.Fatal(err)
	}
	return container
}

func get(ctx context.Context, e *Edge, subdomain string) int {
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "http://"+subdomain+".lazycloud.localhost:8082/", nil))
	return w.Code
}

func TestLatestFallsBackOnlyToAnOlderRelease(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	older := routedWorkload(t, pool, host, "deploying-0123abcd", 2, 1)
	routedWorkload(t, pool, host, "rolledback-0123abcd", 1, 2)
	dbtest.OwnWorkspaces(t, pool)
	heads := connectHost(t, e, host)

	served := func(subdomain string) string {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			get(ctx, e, subdomain)
		}()
		var container string
		select {
		case container = <-heads:
		case <-e.publish:
			cancel()
		}
		<-done
		return container
	}
	if got := served("deploying-0123abcd"); got != older.String() {
		t.Fatalf("deployed v2 with only v1 ready, latest was served by %q; want the v1 container %s", got, older)
	}
	if got := served("rolledback-0123abcd"); got != "" {
		t.Fatalf("rolled back to v1, latest was served by the v2 container %s", got)
	}
}

func TestARequestOutlastsAContainerBrieflyNotRunningOnItsRestartingHost(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	routedWorkload(t, pool, host, "web-0123abcd", 1, 1)
	go func() { _ = e.Run(t.Context()) }()
	heads := make(chan string, 2*maxNotRunningTries)
	back := time.Now().Add(time.Second)
	parkStreams(t, e, host, func(ctx context.Context) hostproto.HostData_ForwardServer {
		return &restartingStream{answeringStream: answeringStream{ctx: ctx, heads: heads}, back: back}
	})

	if code := get(t.Context(), e, "web-0123abcd"); code != http.StatusOK {
		t.Fatalf("a request while the host's agent restarted for a second answered %d; want it served once the container is back", code)
	}
}

func TestARequestNeverTakesADeadHostStream(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	container := routedWorkload(t, pool, host, "web-0123abcd", 1, 1)
	heads := connectHost(t, e, host)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	onDead := make(chan string, 1)
	e.hosts.mu.Lock()
	streams := e.hosts.poolLocked(host)
	streams.idle = append(streams.idle, &parkedStream{stream: &answeringStream{ctx: gone, heads: onDead}, done: make(chan struct{})})
	e.hosts.mu.Unlock()

	if code := get(t.Context(), e, "web-0123abcd"); code != http.StatusOK {
		t.Fatalf("a request after a host stream died answered %d; want it served on the live stream", code)
	}
	select {
	case served := <-heads:
		if served != container.String() {
			t.Fatalf("the request reached container %s; want %s", served, container)
		}
	case <-onDead:
		t.Fatal("the request was sent on the dead stream")
	}
}

func TestAWaitingRequestPublishesItsDemand(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ws, wl, rel, _, _ := releaseFixture(t, pool)
	dbtest.OwnWorkspaces(t, pool)
	acquiring(t, e, ws, wl, rel)
	loads, wake := e.collectLoads(time.Now())
	if len(loads) != 1 || loads[0].Release != rel || loads[0].Waiting != 1 || len(wake) != 1 || wake[0] != rel {
		t.Fatalf("published %v waking %v; want release %s with one waiting request, woken", loads, wake, rel)
	}
}

func TestBufferedBodiesStayWithinTheEdgeBudget(t *testing.T) {
	t.Parallel()
	e := newTestEdge(t, nil)
	if !e.bodies.reserve(maxBufferedBodyBytes - 10) {
		t.Fatal("reserve within the budget refused")
	}
	read := func(bytes int) (*requestBody, error) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(strings.Repeat("x", bytes)))
		return e.readBody(req, http.NewResponseController(httptest.NewRecorder()), true)
	}
	if _, err := read(64); !errors.Is(err, errBufferFull) {
		t.Fatalf("read past the budget: %v; want errBufferFull", err)
	}
	held, err := read(8)
	if err != nil {
		t.Fatalf("read within the budget after a refused read: %v; want the refused read's bytes returned", err)
	}
	if _, err := read(8); !errors.Is(err, errBufferFull) {
		t.Fatalf("read past the budget while a body is held: %v; want errBufferFull", err)
	}
	held.release()
	if _, err := read(8); err != nil {
		t.Fatalf("read within the budget after a release: %v", err)
	}
}

type acquireCounter struct {
	dbtest.StatementCounter
	acquires atomic.Int64
}

func (c *acquireCounter) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	c.acquires.Add(1)
	return ctx
}

func (*acquireCounter) TraceAcquireEnd(context.Context, *pgxpool.Pool, pgxpool.TraceAcquireEndData) {}

func TestUnknownHostsReachTheDatabaseAtMostOncePerInterval(t *testing.T) {
	t.Parallel()
	var reads acquireCounter
	pool := dbtest.Traced(t, dbtest.New(t), &reads)
	e := newTestEdgeConfig(t, pool, Config{RequestFlush: RequestFlush, MissReloadInterval: time.Hour})
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, label := range []string{"nothing-0123abcd", uuid.NewString()} {
		host := label + ".lazycloud.localhost:8082"
		before := reads.acquires.Load()
		if _, err := e.resolve(t.Context(), host); !errors.Is(err, errNoRoute) {
			t.Fatalf("first miss of %s: %v", host, err)
		}
		first := reads.acquires.Load()
		if first == before {
			t.Fatalf("the first miss of %s did not look the host up", host)
		}
		if _, err := e.resolve(cancelled, host); err == nil {
			t.Fatalf("a second miss of %s resolved", host)
		}
		if again := reads.acquires.Load(); again != first {
			t.Fatalf("a second miss of %s within the interval reached the database", host)
		}
	}
}

type fakeListen struct {
	grpc.ServerStream
	ctx context.Context
}

func (f *fakeListen) Context() context.Context          { return f.ctx }
func (f *fakeListen) Send(*hostproto.ListenEvent) error { return nil }
func (f *fakeListen) SetHeader(metadata.MD) error       { return nil }
func (f *fakeListen) SendHeader(metadata.MD) error      { return nil }
func (f *fakeListen) SetTrailer(metadata.MD)            {}

func TestShutdownEndsListen(t *testing.T) {
	t.Parallel()
	e := newTestEdge(t, dbtest.New(t))
	host := uuid.New()
	listening := make(chan struct{})
	s := &Server{edge: e, hostOf: func(context.Context) (compute.HostID, bool) {
		close(listening)
		return compute.HostID(host), true
	}}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = s.Listen(&hostproto.ListenRequest{}, &fakeListen{ctx: t.Context()})
	}()
	<-listening
	e.Shutdown()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("Listen kept running after Shutdown")
	}
}

func waitForKick(t *testing.T, e *Edge) {
	t.Helper()
	select {
	case <-e.publish:
	case <-time.After(10 * time.Second):
		t.Fatal("no waiting request published its demand")
	}
}

func TestCustomHostnameServesOnlyThroughTheWorkspaceOwnersRegistration(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ctx := t.Context()
	var owner, stranger uuid.UUID
	err := pool.QueryRow(ctx, `
with o as (insert into users (email) values ('owner@test') returning id),
     s as (insert into users (email) values ('stranger@test') returning id),
     ws as (insert into workspaces (name) values ('ws') returning id),
     m as (insert into workspace_members (workspace_id, user_id, role) select ws.id, o.id, 'owner' from ws, o),
     a as (insert into apps (workspace_id, name, state) select id, 'shop', 'active' from ws returning id),
     w as (insert into workloads (app_id, kind, name, desired_state) select id, 'asgi', 'web', 'active' from a returning id),
     r as (insert into http_routes (workload_id, subdomain, hostname) select id, 'web-0123abcd', 'shop.example.com' from w)
select o.id, s.id from o, s`).Scan(&owner, &stranger)
	if err != nil {
		t.Fatal(err)
	}
	serves := func() bool {
		routes, err := e.loadRoutes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return routes.byHostname["shop.example.com"] != nil
	}
	if _, err := pool.Exec(ctx, `insert into custom_domains (user_id, hostname, phase) values ($1, 'shop.example.com', 'ready')`, stranger); err != nil {
		t.Fatal(err)
	}
	if serves() {
		t.Fatal("a stranger's registration made the workspace's route serve")
	}
	if _, err := pool.Exec(ctx, `update custom_domains set user_id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	if !serves() {
		t.Fatal("the owner's ready registration does not serve the route")
	}
	if err := e.RemoveDomain(ctx, identity.UserID(owner), "shop.example.com"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("remove a domain a route holds: %v; want a DomainConflict refusal", err)
	}
}

func releaseFixture(t *testing.T, pool *pgxpool.Pool) (workspace, workload, release, container, app uuid.UUID) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ('ws') returning id),
     a as (insert into apps (workspace_id, name, state) select id, 'shop', 'active' from ws returning id),
     w as (insert into workloads (app_id, kind, name, desired_state) select id, 'endpoint', 'web', 'active' from a returning id),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, '{}'::jsonb, sha256('spec'), sha256('src') from w returning id, workload_id),
     c as (insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes)
           select ws.id, r.id, r.workload_id, 'stopped', 1, 1000, 1 << 28 from ws, r returning id)
select ws.id, w.id, r.id, c.id, a.id from ws, w, r, c, a`).Scan(&workspace, &workload, &release, &container, &app)
	if err != nil {
		t.Fatal(err)
	}
	return workspace, workload, release, container, app
}

func retention(t *testing.T, pool *pgxpool.Pool, workspace uuid.UUID) time.Duration {
	t.Helper()
	kept, err := billing.Retention(t.Context(), pool, workspace)
	if err != nil {
		t.Fatal(err)
	}
	return kept
}

// One pass deletes everything past the retention, however many batches that
// is. Output lines a server of the previous release wrote carry no
// workspace and are kept seven days.
func TestRetentionPassDeletesEveryExpiredBatch(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ctx := t.Context()
	ws, wl, rel, c, _ := releaseFixture(t, pool)
	dbtest.OwnWorkspaces(t, pool)
	old := time.Now().Add(-retention(t, pool, ws) - time.Hour)
	rows := pruneBatch*2 + 5
	if _, err := pool.Exec(ctx, `
insert into http_requests (id, workspace_id, workload_id, release_id, method, path, status, started_at, duration_ms, request_bytes, response_bytes)
select gen_random_uuid(), $1, $2, $3, 'GET', '/', 200, $4, 1, 0, 0 from generate_series(1, $5)`, ws, wl, rel, old, rows); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
insert into container_logs (container_id, workspace_id, stream, data, logged_at)
select $1::uuid, $2::uuid, 'stdout', 'old', $3::timestamptz from generate_series(1, $4::int)
union all select $1::uuid, $2::uuid, 'stdout', 'new', now()
union all select $1::uuid, null, 'stdout', 'eight days old, no workspace', now() - interval '8 days'
union all select $1::uuid, null, 'stdout', 'six days old, no workspace', now() - interval '6 days'`, c, ws, old, rows); err != nil {
		t.Fatal(err)
	}
	e.prune(ctx)
	requests := dbtest.One[int](t, pool, "select count(*) from http_requests")
	rowsOf, err := pool.Query(ctx, "select data from container_logs order by id")
	if err != nil {
		t.Fatal(err)
	}
	logs, err := pgx.CollectRows(rowsOf, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if requests != 0 || !slices.Equal(logs, []string{"new", "six days old, no workspace"}) {
		t.Fatalf("after one pass %d records and the lines %q remain; want no record and the two lines still kept", requests, logs)
	}
}

// A request record is kept for the plan's retention after the request
// ends, by the plan the workspace has when the pass runs. A workspace with
// no owner has no plan, and its records stay.
func TestRequestRecordsAreKeptForThePlansRetention(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ws, wl, rel, _, app := releaseFixture(t, pool)
	record := func(started time.Time, took time.Duration) uuid.UUID {
		t.Helper()
		rec := requestRecord{
			id: uuid.New(), workspace: ws, app: app, workload: wl, release: rel, method: "GET", path: "/", status: 200,
			started: started, duration: took,
		}
		if err := e.insertRequests(t.Context(), []requestRecord{rec}, nil); err != nil {
			t.Fatal(err)
		}
		return rec.id
	}
	remaining := func() []uuid.UUID {
		t.Helper()
		rows, err := pool.Query(t.Context(), "select id from http_requests order by started_at, duration_ms")
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}

	ancient := record(time.Now().Add(-10*365*24*time.Hour), 0)
	e.prune(t.Context())
	if got := remaining(); !slices.Equal(got, []uuid.UUID{ancient}) {
		t.Fatalf("a workspace with no owner has %v after a pass; want its one record kept", got)
	}
	dbtest.Exec(t, pool, "delete from http_requests")

	dbtest.OwnWorkspaces(t, pool)
	long := retention(t, pool, ws)
	dbtest.Exec(t, pool, "update billing_accounts set complimentary_since = null")
	short := retention(t, pool, ws)
	dbtest.Exec(t, pool, "update billing_accounts set complimentary_since = now()")
	if short >= long {
		t.Fatalf("the account's own plan keeps %s and a complimentary one %s; want the complimentary one longer", short, long)
	}
	start := time.Now().Add(-short - time.Minute)
	quick := record(start, 0)
	streamed := record(start, 10*time.Minute)
	e.prune(t.Context())
	if got := remaining(); !slices.Equal(got, []uuid.UUID{quick, streamed}) {
		t.Fatalf("on the longer plan %v remain; want both records", got)
	}
	dbtest.Exec(t, pool, "update billing_accounts set complimentary_since = null")
	e.prune(t.Context())
	if got := remaining(); !slices.Equal(got, []uuid.UUID{streamed}) {
		t.Fatalf("on the shorter plan %v remain; want only the request that ended within its retention", got)
	}
}

func TestQueuedRecordsAreWrittenAtShutdown(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ws, wl, rel, _, app := releaseFixture(t, pool)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.writeRequests(ctx); close(done) }()
	for range 3 {
		e.queueRecord(requestRecord{
			id: uuid.New(), workspace: ws, app: app, workload: wl, release: rel, method: "GET", path: "/", status: 200,
			started: time.Now(), responseBytes: 1000,
		})
	}
	cancel()
	<-done
	var n int
	if err := pool.QueryRow(t.Context(), `select count(*) from http_requests`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("%d records written at shutdown; want 3", n)
	}
}

func TestRequestsOfAReleaseWithACallbackURLAreCalledBackOnce(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ctx := t.Context()
	var mu sync.Mutex
	got := map[string]http.Header{}
	bodies := map[string][]byte{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.Header.Get("X-Request-ID")], bodies[r.Header.Get("X-Request-ID")] = r.Header.Clone(), body
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(receiver.Close)
	ws, wl, rel, _, app := releaseFixture(t, pool)
	if _, err := pool.Exec(ctx, `update releases set spec = jsonb_build_object('callback_url', $2::text) where id = $1`, rel, receiver.URL+"/hook"); err != nil {
		t.Fatal(err)
	}
	outcomes := map[int]string{200: "succeeded", 404: "succeeded", 503: "failed", 499: "cancelled"}
	var batch []requestRecord
	ids := map[string]int{}
	for status := range outcomes {
		rec := requestRecord{
			id: uuid.New(), workspace: ws, app: app, workload: wl, release: rel, method: "POST", path: "/", status: status,
			started: time.Now(), duration: 1500 * time.Millisecond, responseBytes: int64(status),
		}
		ids[rec.id.String()] = status
		batch = append(batch, rec)
	}
	for range 2 {
		if err := e.insertRequests(ctx, batch, nil); err != nil {
			t.Fatal(err)
		}
	}

	s := secretstest.New(t, pool)
	config := callbacks.DefaultCallbackConfig()
	config.AllowPrivateTargets = true
	deliverer, err := callbacks.NewCallbacks(pool, s, config, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := deliverer.Deliver(ctx); err != nil || n != len(batch) {
		t.Fatalf("delivered %d callbacks (%v); want %d", n, err, len(batch))
	}
	if n, err := deliverer.Deliver(ctx); err != nil || n != 0 {
		t.Fatalf("a second pass delivered %d (%v); want none", n, err)
	}
	signing, err := s.SigningKey(ctx, identity.WorkspaceID(ws))
	if err != nil {
		t.Fatal(err)
	}
	for id, status := range ids {
		header, body := got[id], bodies[id]
		if header == nil {
			t.Fatalf("request %s (status %d) was not called back", id, status)
		}
		if header.Get("X-Task-Signature") != callbacks.Sign(signing, body, header.Get("X-Task-Timestamp")) {
			t.Fatalf("callback of %s is not signed with the workspace key", id)
		}
		if header.Get("X-Task-Status") != outcomes[status] {
			t.Fatalf("callback of a %d request reports %s; want %s", status, header.Get("X-Task-Status"), outcomes[status])
		}
	}
}

func TestAReleasesCallbacksPastTheCapAreRecordedAsFailed(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ctx := t.Context()
	ws, wl, rel, _, app := releaseFixture(t, pool)
	if _, err := pool.Exec(ctx, `update releases set spec = '{"callback_url": "https://hooks.example.com/r"}' where id = $1`, rel); err != nil {
		t.Fatal(err)
	}
	records := func(n int) []requestRecord {
		out := make([]requestRecord, n)
		for i := range out {
			out[i] = requestRecord{id: uuid.New(), workspace: ws, app: app, workload: wl, release: rel, method: "POST", path: "/", status: 200, started: time.Now()}
		}
		return out
	}
	if err := e.insertRequests(ctx, records(maxPendingCallbacks-2), nil); err != nil {
		t.Fatal(err)
	}
	if err := e.insertRequests(ctx, records(5), nil); err != nil {
		t.Fatal(err)
	}
	var pending, dropped int
	if err := pool.QueryRow(ctx, `
select count(*) filter (where state = 'pending'), count(*) filter (where state = 'failed')
from task_callbacks where release_id = $1`, rel).Scan(&pending, &dropped); err != nil {
		t.Fatal(err)
	}
	if pending != maxPendingCallbacks || dropped != 3 {
		t.Fatalf("%d pending and %d failed; want %d and 3", pending, dropped, maxPendingCallbacks)
	}
}

func TestDomainRegistrationFollowsThePlan(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	provider := &countingProvider{}
	e := newTestEdgeConfig(t, pool, Config{Domains: provider, RequestFlush: RequestFlush, MissReloadInterval: MissReloadInterval})
	dbtest.NewWorkspace(t, pool, "ws")
	dbtest.OwnWorkspaces(t, pool)
	var user uuid.UUID
	if err := pool.QueryRow(t.Context(), `update billing_accounts set complimentary_since = null returning user_id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RegisterDomain(t.Context(), identity.UserID(user), "shop.example.com"); apitypes.CodeOf(err) != apitypes.PaymentRequired || provider.created != 0 {
		t.Fatalf("register on the Free plan: %v, %d provider calls; want a PaymentRequired refusal and none", err, provider.created)
	}
}

type countingProvider struct {
	Provider
	created int
}

func (p *countingProvider) CreateHostname(context.Context, string) (ProviderHostname, error) {
	p.created++
	return ProviderHostname{}, errors.New("not reached in this test")
}

func TestReleaseHostsOfAPausedAppTakeOnlyWorkingTreeCalls(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ctx := t.Context()
	var deployed, workingTree uuid.UUID
	err := pool.QueryRow(ctx, `
with ws as (insert into workspaces (name) values ('ws') returning id),
     a as (insert into apps (workspace_id, name, state) select id, 'reports', 'paused' from ws returning id),
     w as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'summarize', 'active' from a returning id),
     d as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, '{"kind": "function", "name": "summarize"}', sha256('v1'), sha256('src') from w returning id),
     r as (insert into releases (workload_id, spec, spec_digest, source_sha256)
           select id, '{"kind": "function", "name": "summarize"}', sha256('run'), sha256('src') from w returning id)
select d.id, r.id from d, r`).Scan(&deployed, &workingTree)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "update workloads set active_release_id = $1", deployed); err != nil {
		t.Fatal(err)
	}
	dbtest.OwnWorkspaces(t, pool)
	run, err := e.resolve(ctx, workingTree.String()+".lazycloud.localhost:8082")
	if err != nil || run.workload.refusal != nil {
		t.Fatalf("working-tree host of a paused app %+v %v, want accepting", run.workload, err)
	}
	version, err := e.resolve(ctx, deployed.String()+".lazycloud.localhost:8082")
	if err != nil || version.workload.refusal == nil {
		t.Fatalf("deployed version host of a paused app %+v %v, want refusing", version.workload, err)
	}
}

func TestARequestForAPausedAppIsToldItIsPausedAndTheCommandThatResumesIt(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	routedWorkload(t, pool, host, "paused-0123abcd", 1, 1)
	pod, _ := podFixture(t, pool, host, "pods", 4)
	release := dbtest.One[uuid.UUID](t, pool, "select active_release_id from workloads where id = $1", pod)
	dbtest.Exec(t, pool, "update apps set state = 'paused'")
	e := newTestEdge(t, pool)
	for what, host := range map[string]string{
		"a deployed workload": "paused-0123abcd",
		"a pod":               release.String() + "-" + strconv.Itoa(podFixturePort),
	} {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+".lazycloud.localhost:8082/", nil))
		if want := "the app is paused; resume it with `lazycloud app resume shop`"; w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), want) {
			t.Errorf("a request for %s of a paused app answers %d %s; want 404 %q", what, w.Code, w.Body, want)
		}
	}
}

// acquiring asks the edge for a container of release rel and returns the
// request's target and where its result arrives, once the edge has kicked
// the scheduler for it.
func acquiring(t *testing.T, e *Edge, ws, wl, rel uuid.UUID) (target, <-chan error) {
	t.Helper()
	r, err := e.release(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	target := target{workload: &workload{id: wl, workspace: identity.WorkspaceID(ws)}, release: r}
	done := make(chan error, 1)
	go func() {
		_, err := e.acquire(t.Context(), target, time.Now().Add(10*time.Second), nil)
		done <- err
	}()
	waitForKick(t, e)
	return target, done
}

func TestARequestForAReleaseThatCannotStartFailsWithTheCause(t *testing.T) {
	t.Parallel()
	failStart := func(t *testing.T, pool *pgxpool.Pool, ws, rel uuid.UUID, ago time.Duration, message string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `
with stopped as (
    insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, stop_reason, exit_message, stopped_at)
    values ($1, $2, (select workload_id from releases where id = $2), 'stopped', 1, 1000, 1 << 28, 'start_failed', $4, now() - make_interval(secs => $3))
)
update releases set start_failures = 3 where id = $2`, ws, rel, ago.Seconds(), message); err != nil {
			t.Fatal(err)
		}
	}
	failLoad := func(t *testing.T, pool *pgxpool.Pool, _, rel uuid.UUID, _ time.Duration, message string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `
with stopped as (update containers set stop_reason = 'load_error', stopped_at = now() where release_id = $1)
update releases set load_error = $2 where id = $1`, rel, message); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		fail       func(*testing.T, *pgxpool.Pool, uuid.UUID, uuid.UUID, time.Duration, string)
		cause      string
		oldFailure bool
	}{
		"start failure": {fail: failStart, cause: "exit code 1: secret DATABASE_URL is not set", oldFailure: true},
		"load error":    {fail: failLoad, cause: "no database configured"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			e := newTestEdge(t, pool)
			ws, wl, rel, _, _ := releaseFixture(t, pool)
			dbtest.OwnWorkspaces(t, pool)
			wake := func() {
				e.mu.Lock()
				e.workloads[wl].wake()
				e.mu.Unlock()
			}
			if c.oldFailure {
				c.fail(t, pool, ws, rel, time.Hour, "pull image: not found")
			}
			target, done := acquiring(t, e, ws, wl, rel)
			if c.oldFailure {
				wake()
				waitForKick(t, e)
			}

			c.fail(t, pool, ws, rel, 0, c.cause)
			wake()
			var failed *releaseFailedError
			select {
			case err := <-done:
				if !errors.As(err, &failed) || !strings.Contains(failed.reason, c.cause) {
					t.Fatalf("the waiting request ended with %v; want the cause", err)
				}
			case <-time.After(testkit.WaitLimit):
				t.Fatal("the waiting request did not fail once the release could not start")
			}
			if c.oldFailure {
				_, err := e.acquire(t.Context(), target, time.Now().Add(10*time.Second), nil)
				if !errors.As(err, &failed) || !strings.Contains(failed.reason, c.cause) {
					t.Fatalf("a request within the backoff ended with %v; want the cause", err)
				}
			}
		})
	}
}

// containerReads counts the statements a pool finished that name container.
type containerReads struct {
	container uuid.UUID
	finished  atomic.Int64
}

type namesContainer struct{}

func (c *containerReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, namesContainer{}, slices.Contains(data.Args, any(c.container)))
}

func (c *containerReads) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if names, _ := ctx.Value(namesContainer{}).(bool); names {
		c.finished.Add(1)
	}
}

func TestARequestToAStartingPodContainerIsHeldUntilItIsReady(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	pod, _ := podFixture(t, pool, host, "starting", 1)
	var container uuid.UUID
	if err := pool.QueryRow(t.Context(), `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
select a.workspace_id, w.active_release_id, w.id, 'starting', $2, 1, 1000, 1 << 28
from workloads w join apps a on a.id = w.app_id where w.id = $1 returning id`, pod, host).Scan(&container); err != nil {
		t.Fatal(err)
	}
	reads := containerReads{container: container}
	e := newTestEdge(t, dbtest.Traced(t, pool, &reads))
	connectHost(t, e, host)

	answer := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, e.ContainerPortURL(container, podFixturePort), nil))
		answer <- w.Code
	}()
	// The edge reads the container once to find its pod and again to find
	// its state, so after two reads it has seen the container starting.
	testkit.Eventually(t, "the edge has read the starting container and not answered", func() bool {
		select {
		case code := <-answer:
			t.Fatalf("a request to a container that is still starting answered %d at once; want it held until the container is ready", code)
		default:
		}
		return reads.finished.Load() >= 2
	})
	if _, err := pool.Exec(t.Context(), `update containers set state = 'ready', ready_at = now() where id = $1`, container); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-answer:
		if code != http.StatusOK {
			t.Fatalf("the held request answered %d once the container was ready; want 200", code)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the held request was not served once the container was ready")
	}
}

// upgradingStream is one host stream whose container accepts an upgrade,
// then sends a frame of each size it is given and closes on a size of zero.
type upgradingStream struct {
	grpc.ServerStream
	ctx      context.Context
	frames   <-chan int
	upgraded bool
}

func (s *upgradingStream) Context() context.Context { return s.ctx }

func (s *upgradingStream) Send(*hostproto.ForwardDown) error { return nil }

func (s *upgradingStream) Recv() (*hostproto.ForwardUp, error) {
	if !s.upgraded {
		s.upgraded = true
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{
			Status: http.StatusSwitchingProtocols, Headers: []*hostproto.Header{{Name: "Connection", Value: "Upgrade"}, {Name: "Upgrade", Value: "websocket"}},
		}}}, nil
	}
	select {
	case size := <-s.frames:
		if size == 0 {
			return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}, nil
		}
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Data{Data: make([]byte, size)}}, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// upgradedConnection has host's containers upgrade their connections, opens
// one through e to the workload answering at address, and returns a func
// that has the workload send size bytes and reads them; a size of zero
// closes.
func upgradedConnection(t *testing.T, e *Edge, host uuid.UUID, address string) (receive func(size int)) {
	t.Helper()
	frames := make(chan int)
	parkStreams(t, e, host, func(ctx context.Context) hostproto.HostData_ForwardServer {
		return &upgradingStream{ctx: ctx, frames: frames}
	})
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: "+address+"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade answered %d; want 101", resp.StatusCode)
	}
	return func(size int) {
		t.Helper()
		frames <- size
		if _, err := io.CopyN(io.Discard, reader, int64(size)); err != nil {
			t.Fatalf("read %d bytes of the upgraded connection: %v", size, err)
		}
	}
}

const routedAddress = "web-0123abcd.lazycloud.localhost:8082"

// routedHost inserts a workload answering at routedAddress with one ready
// container on a new host, and returns the host.
func routedHost(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	routedWorkload(t, pool, host, "web-0123abcd", 1, 1)
	return host
}

// writingRequests has e write its request records and egress until the
// test ends.
func writingRequests(t *testing.T, e *Edge) {
	t.Helper()
	written := make(chan struct{})
	go func() {
		defer close(written)
		e.writeRequests(t.Context())
	}()
	t.Cleanup(func() { <-written })
}

type bookedConnection struct {
	Records       int
	Status        int
	ResponseBytes int64
	Egress        int64
}

func booked(t *testing.T, pool *pgxpool.Pool) bookedConnection {
	t.Helper()
	var b bookedConnection
	if err := pool.QueryRow(t.Context(), `
select count(*), coalesce(max(status), 0), coalesce(max(response_bytes), 0), (select coalesce(sum(bytes), 0) from egress_quarters)
from http_requests`).Scan(&b.Records, &b.Status, &b.ResponseBytes, &b.Egress); err != nil {
		t.Fatal(err)
	}
	return b
}

// A connection's bytes are billed while it is open, into the quarter they
// are sent in: a long WebSocket outlives the quarters metering has already
// priced. Its record shows the total once it closes and bills nothing more.
func TestAnUpgradedConnectionsBytesAreBilledWhileItIsOpen(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	writingRequests(t, e)
	receive := upgradedConnection(t, e, routedHost(t, pool), routedAddress)

	const frame = 1 << 20
	receive(frame)
	open := testkit.Await(t, "the open connection's bytes are billed", func() (bookedConnection, bool) {
		b := booked(t, pool)
		return b, b.Egress >= frame
	})
	if open.Egress != frame || open.Records != 0 {
		t.Fatalf("with the connection open after %d bytes, billed %+v; want those bytes and no record yet", frame, open)
	}
	receive(frame)
	receive(0)
	closed := testkit.Await(t, "the closed connection is recorded", func() (bookedConnection, bool) {
		b := booked(t, pool)
		return b, b.Records == 1
	})
	if want := (bookedConnection{Records: 1, Status: http.StatusSwitchingProtocols, ResponseBytes: 2 * frame, Egress: 2 * frame}); closed != want {
		t.Fatalf("the closed connection is booked as %+v; want %+v", closed, want)
	}
}

// A connection still open when the server stops never writes its record, so
// the last flush bills what it sent.
func TestAnOpenConnectionsBytesAreBilledWhenTheServerStops(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdgeConfig(t, pool, Config{RequestFlush: time.Hour, MissReloadInterval: MissReloadInterval})
	running, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		e.writeRequests(running)
	}()
	t.Cleanup(stop)
	receive := upgradedConnection(t, e, routedHost(t, pool), routedAddress)

	const frame = 1 << 20
	receive(frame)
	// The edge has counted a frame once the client reads the next one.
	receive(1)
	stop()
	<-stopped
	if got := booked(t, pool); got.Egress < frame || got.Records != 0 {
		t.Fatalf("the server stopped with a connection open after %d bytes and billed %+v; want those bytes and no record", frame, got)
	}
}
