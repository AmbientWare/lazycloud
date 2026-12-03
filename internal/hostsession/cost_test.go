package hostsession_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const syncSpan = "hostsession.sync"

// queryCounter records each statement a sampled session runs, with the span
// it ran under and how many syncs had begun by then.
type queryCounter struct {
	mu         sync.Mutex
	spans      *tracetest.SpanRecorder
	statements []statement
}

type statement struct {
	span  trace.SpanID
	syncs int
}

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	span := trace.SpanContextFromContext(ctx)
	if !span.IsSampled() {
		return ctx
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statements = append(c.statements, statement{span: span.SpanID(), syncs: c.syncs()})
	return ctx
}

func (c *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *queryCounter) syncs() int {
	n := 0
	for _, s := range c.spans.Started() {
		if s.Name() == syncSpan {
			n++
		}
	}
	return n
}

func (c *queryCounter) begun() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.syncs()
}

// sync counts the statements of the session's nth sync. A start keeps the
// span of the sync that first saw it, so a statement belongs to the sync it
// ran in, under a span of any sync. again makes the session sync once more,
// which shows the nth is over.
func (c *queryCounter) sync(t *testing.T, n int, again func()) int64 {
	t.Helper()
	return testkit.Await(t, "the sync ends", func() (int64, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.syncs() <= n {
			again()
			return 0, false
		}
		parent, ofSync := map[trace.SpanID]trace.SpanID{}, map[trace.SpanID]bool{}
		for _, s := range c.spans.Started() {
			parent[s.SpanContext().SpanID()] = s.Parent().SpanID()
			ofSync[s.SpanContext().SpanID()] = s.Name() == syncSpan
		}
		count := int64(0)
		for _, st := range c.statements {
			at := st.span
			for at.IsValid() && !ofSync[at] {
				at = parent[at]
			}
			if st.syncs == n && ofSync[at] {
				count++
			}
		}
		return count, true
	})
}

func sampled(ctx context.Context) context.Context {
	var id trace.TraceID
	_, _ = rand.Read(id[:])
	return trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: id, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled, Remote: true,
	}))
}

// countedHarness serves a host whose session syncs only when woken, and
// returns what wakes it.
func countedHarness(t *testing.T) (h *harness, host compute.HostID, ctx context.Context, queries *queryCounter, again func()) {
	t.Helper()
	base := dbtest.New(t)
	queries = &queryCounter{}
	h = serveWith(t, dbtest.Traced(t, base, queries), storagetest.Config(t), func(c *hostsession.Config) { c.TouchInterval = time.Hour })
	queries.mu.Lock()
	queries.spans = h.spans
	queries.mu.Unlock()
	host, ctx = h.enroll()
	return h, host, sampled(ctx), queries, func() {
		dbtest.Exec(t, base, "select pg_notify($1, $2)", string(database.ChannelHost), host.String())
	}
}

func (h *harness) replicate(container uuid.UUID, n int) {
	h.t.Helper()
	dbtest.Exec(h.t, h.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select workspace_id, release_id, (select workload_id from releases where id = release_id), 'starting', host_id, slots, cpu_millis, memory_bytes, now()
from containers, generate_series(1, $2) where id = $1`, container, n)
}

func TestImageQueriesPerSyncDoNotGrowWithReplicas(t *testing.T) {
	t.Parallel()
	sending1, waiting1 := syncStatements(t, 1)
	sending2, _ := syncStatements(t, 2)
	sending4, waiting4 := syncStatements(t, 4)
	t.Logf("sending 1, 2 and 4 replicas: %d, %d and %d statements; waiting: %d and %d", sending1, sending2, sending4, waiting1, waiting4)
	if waiting4 != waiting1 {
		t.Errorf("a waiting sync ran %d statements for one replica and %d for four", waiting1, waiting4)
	}
	if perReplica := sending2 - sending1; sending4-sending2 != 2*perReplica {
		t.Errorf("sending starts grew by %d statements from one replica to two and by %d from two to four", perReplica, sending4-sending2)
	}
	one, many := startStatements(t, 1, 1), startStatements(t, 4, 3)
	t.Logf("a start with one volume and one cloud bucket ran %d statements; with four and three, %d", one, many)
	if many != one {
		t.Errorf("a start ran %d statements with four volumes and three cloud buckets, %d with one of each", many, one)
	}
}

func syncStatements(t *testing.T, replicas int) (sending, waiting int64) {
	t.Helper()
	h, host, ctx, counter, again := countedHarness(t)
	ref := reference("a")
	h.publish(ref, h.storeLayer("a"))
	h.replicate(h.startingImage(host, ref), replicas-1)
	_, managed := h.startingWith(host, `{"handler": "reports:summarize", "image": {"python_version": "3.12"}}`)
	h.replicate(managed, replicas-1)
	old := reference("old")
	waiterWS, waiter := h.startingWith(host, `{"handler": "reports:summarize", "secrets": ["TOKEN"],
		"image": {"python_version": "3.12", "image_id": "img_0123456789abcdef01234567", "reference": "`+old+`"}}`)
	if _, err := h.secrets.Set(t.Context(), waiterWS, "TOKEN", "hunter2-hunter2"); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, h.pool, `insert into images (digest, id, dockerfile, python_version, architecture, reference, ready_at)
		values (sha256('unconverted'), 'img_0123456789abcdef01234567', 'FROM scratch', '3.12', 'amd64', $1, now())`, old)
	h.replicate(waiter, replicas-1)

	in := commands(t, open(t, ctx, h.client))
	for range 2 * replicas {
		next(t, in, func(m *hostproto.ServerMessage) bool { return m.GetStart() != nil })
	}
	sending = counter.sync(t, 1, again)
	waiting = counter.sync(t, counter.begun()+1, again)
	return sending, waiting
}

func startStatements(t *testing.T, volumes, buckets int) int64 {
	t.Helper()
	h, host, ctx, queries, again := countedHarness(t)
	var mounts []string
	for n := range volumes {
		mounts = append(mounts, fmt.Sprintf(`{"name": "data%d", "mount_path": "data%d"}`, n, n))
	}
	for n := range buckets {
		mounts = append(mounts, fmt.Sprintf(`{"name": "bucket%d", "mount_path": "bucket%d", "cloud_bucket": {"bucket": "customer-%d",
			"region": "us-east-2", "access_key_secret": "KEY_%d", "secret_key_secret": "SECRET_%d"}}`, n, n, n, n, n))
	}
	ws, _ := h.startingWith(host, `{"handler": "a:b", "image": {"python_version": "3.12"}, "secrets": ["TOKEN"],
		"volumes": [`+strings.Join(mounts, ",")+`]}`)
	names := []string{"TOKEN"}
	for n := range buckets {
		names = append(names, fmt.Sprintf("KEY_%d", n), fmt.Sprintf("SECRET_%d", n))
	}
	for _, name := range names {
		if _, err := h.secrets.Set(t.Context(), ws, name, "value"); err != nil {
			t.Fatal(err)
		}
	}
	stream := open(t, ctx, h.client)
	for receive(t, stream).GetStart() == nil {
	}
	return queries.sync(t, 1, again)
}
