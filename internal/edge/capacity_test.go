package edge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// servingEdge runs an edge with its relay served, as a server does, and
// returns once it is registered.
func servingEdge(t *testing.T, pool *pgxpool.Pool) *Edge {
	t.Helper()
	listener := testkit.Listen(t)
	e := newTestEdgeConfig(t, pool, Config{RelayAddress: listener.Addr().String(), RequestFlush: RequestFlush, MissReloadInterval: MissReloadInterval})
	relay := grpc.NewServer()
	hostproto.RegisterEdgeRelayServer(relay, e.RelayServer())
	var running sync.WaitGroup
	running.Go(func() { _ = e.Run(t.Context()) })
	running.Go(func() { _ = relay.Serve(listener) })
	t.Cleanup(func() {
		relay.Stop()
		running.Wait()
	})
	testkit.Eventually(t, "the edge registers", func() bool {
		var registered bool
		if err := pool.QueryRow(t.Context(), `select exists (select 1 from edges where id = $1)`, e.id).Scan(&registered); err != nil {
			t.Fatal(err)
		}
		return registered
	})
	return e
}

// boundedHost is a host whose containers each serve one request at a time
// and refuse the rest as busy, as a supervisor does, whether the request is
// for a workload or for a port. A request to /hold
// keeps its slot until release is closed; one to /early is answered 401
// once release is closed, with none of its body read, one to /early-open
// the same with a response that never ends, and one to /early-lost the
// same with a response the host's stream fails in. Once release is closed
// the host's stream fails a request to /lost and the container fails one to
// /failed, before any answer. A container is free again when its request's
// stream ends, however it ends. Its agent
// is one from before admission unless admits is set: it reads a body as
// soon as it has the head and never says a request was admitted. With
// oldContainers set its containers are from before admission: the agent
// says admitted at once, and the container may refuse the request after
// its body.
type boundedHost struct {
	release       chan struct{}
	admits        bool
	oldContainers bool
	mu            sync.Mutex
	serving       map[string]bool
	// bodies is the length of the body of each request served.
	bodies []int
	// heads is the headers of each request the host was sent.
	heads []http.Header
	// broke is how the edge first broke the protocol with this agent.
	broke string
}

func newBoundedHost() *boundedHost {
	return &boundedHost{release: make(chan struct{}), serving: map[string]bool{}}
}

func (h *boundedHost) inFlight() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.serving)
}

// served returns the length of each body the host's containers were sent
// whole, and how the edge broke the protocol, if it did.
func (h *boundedHost) served() (bodies []int, broke string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.bodies), h.broke
}

func (h *boundedHost) breakLocked(how string) {
	if h.broke == "" {
		h.broke = how
	}
}

// sent returns the headers of the last request the host was sent.
func (h *boundedHost) sent(t *testing.T) http.Header {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.heads) == 0 {
		t.Fatal("the host was sent no request")
	}
	return h.heads[len(h.heads)-1]
}

// park keeps streams streams of the host parked at e.
func (h *boundedHost) park(t *testing.T, e *Edge, id uuid.UUID, streams int) {
	t.Helper()
	for range streams {
		parkStreams(t, e, id, func(ctx context.Context) hostproto.HostData_ForwardServer {
			return &boundedStream{ctx: ctx, host: h, headed: make(chan struct{}), sent: make(chan struct{})}
		})
	}
}

// connect holds the host's data connection at e with streams parked.
func (h *boundedHost) connect(t *testing.T, pool *pgxpool.Pool, e *Edge, id uuid.UUID, streams int) {
	t.Helper()
	h.park(t, e, id, streams)
	s := e.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(id), true })
	listening := make(chan struct{})
	go func() {
		defer close(listening)
		_ = s.Listen(&hostproto.ListenRequest{Admits: h.admits}, &fakeListen{ctx: t.Context()})
	}()
	t.Cleanup(func() { <-listening })
	testkit.Eventually(t, "the edge records the host's data connection", func() bool {
		var linked bool
		if err := pool.QueryRow(t.Context(), `select exists (select 1 from host_data_links where host_id = $1 and edge_id = $2)`, id, e.id).Scan(&linked); err != nil {
			t.Fatal(err)
		}
		return linked
	})
}

type boundedStream struct {
	grpc.ServerStream
	ctx    context.Context
	host   *boundedHost
	headed chan struct{}
	// sent is closed when the edge ends the request's body.
	sent      chan struct{}
	container string
	// hold keeps the slot until the host releases it. early answers before
	// the body is read, open with a response that never ends. lost fails
	// the stream where an answer or its end would come, and failed refuses
	// the request as one its container failed. admitted means the container
	// took the request and freed that it gave the slot back. held means the
	// edge keeps the body until it is told the container took the request,
	// which asked records.
	hold, early, open, lost, failed, admitted, freed, held, asked bool
	received                                                      int
	answered                                                      int
}

func (s *boundedStream) freeLocked() {
	if s.admitted && !s.freed {
		s.freed = true
		delete(s.host.serving, s.container)
	}
}

func (s *boundedStream) Context() context.Context { return s.ctx }

func (s *boundedStream) Send(down *hostproto.ForwardDown) error {
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	switch body := down.GetBody().(type) {
	case *hostproto.ForwardDown_Head:
		request := body.Head.GetHttp()
		if port := body.Head.GetPort(); port != nil {
			request = port.GetHttp()
		}
		uri := request.GetUri()
		s.container, s.held = body.Head.GetContainerId(), body.Head.GetHeld()
		s.hold, s.open = uri == "/hold", uri == "/early-open"
		s.lost, s.failed = uri == "/lost" || uri == "/early-lost", uri == "/failed"
		s.early = s.open || uri == "/early" || uri == "/early-lost"
		headers := http.Header{}
		hostproto.HeadersIn(headers, request.GetHeaders())
		s.host.heads = append(s.host.heads, headers)
		if s.held && !s.host.admits {
			s.host.breakLocked("it held the body of a request to an agent that does not admit")
		}
		if s.admitted = !s.host.serving[s.container]; s.admitted {
			s.host.serving[s.container] = true
			context.AfterFunc(s.ctx, func() {
				s.host.mu.Lock()
				defer s.host.mu.Unlock()
				s.freeLocked()
			})
		}
		close(s.headed)
	case *hostproto.ForwardDown_Data:
		if s.held && !s.asked {
			s.host.breakLocked(fmt.Sprintf("it sent %d bytes of a held body before the request was admitted", len(body.Data)))
		}
		s.received += len(body.Data)
	case *hostproto.ForwardDown_End:
		close(s.sent)
	}
	return nil
}

func (s *boundedStream) await(event <-chan struct{}) error {
	select {
	case <-event:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *boundedStream) Recv() (*hostproto.ForwardUp, error) {
	if err := s.await(s.headed); err != nil {
		return nil, err
	}
	s.host.mu.Lock()
	admit := (s.admitted || s.host.oldContainers) && s.held && !s.asked
	s.asked = s.asked || admit
	s.host.mu.Unlock()
	if admit {
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Admitted{Admitted: &hostproto.Admitted{}}}, nil
	}
	s.answered++
	switch {
	case s.answered == 1 && !s.admitted:
		return hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY, "full"), nil
	case s.answered == 1 && s.early:
		if err := s.await(s.host.release); err != nil {
			return nil, err
		}
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: http.StatusUnauthorized}}}, nil
	case s.lost:
		if err := s.await(s.host.release); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.Unavailable, "the host is gone")
	case s.failed:
		if err := s.await(s.host.release); err != nil {
			return nil, err
		}
		return hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, "connection reset by peer"), nil
	case s.answered == 1:
		// The workload answers once it has read the whole body.
		if err := s.await(s.sent); err != nil {
			return nil, err
		}
		if s.hold {
			if err := s.await(s.host.release); err != nil {
				return nil, err
			}
		}
		s.host.mu.Lock()
		s.host.bodies = append(s.host.bodies, s.received)
		s.host.mu.Unlock()
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: http.StatusOK}}}, nil
	case s.answered == 2 && s.open:
		<-s.ctx.Done()
		return nil, s.ctx.Err()
	case s.answered == 2 && s.admitted:
		s.host.mu.Lock()
		s.freeLocked()
		s.host.mu.Unlock()
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}, nil
	}
	return nil, io.EOF
}

const sharedSubdomain = "web-0123abcd"

// sharedWorkload inserts the shared workload with containers ready
// containers of its active release on host.
func sharedWorkload(t *testing.T, pool *pgxpool.Pool, host uuid.UUID, containers int) {
	t.Helper()
	routedWorkload(t, pool, host, sharedSubdomain, 1, 1)
	dbtest.Exec(t, pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, ready_at, slots, cpu_millis, memory_bytes)
select c.workspace_id, c.release_id, c.workload_id, 'ready', c.host_id, now(), 1, 1000, 1 << 28
from containers c, generate_series(2, $1::int)`, containers)
}

// calling sends a GET of path on the shared workload's host to e and returns
// where its status arrives.
func calling(t *testing.T, e *Edge, path string) <-chan int {
	t.Helper()
	return requesting(t, e, http.MethodGet, path, nil)
}

// posting sends a POST of size bytes to the shared workload's host at e and
// returns where its status arrives.
func posting(t *testing.T, e *Edge, size int) <-chan int {
	t.Helper()
	return requesting(t, e, http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("b"), size)))
}

func requesting(t *testing.T, e *Edge, method, path string, body io.Reader) <-chan int {
	t.Helper()
	answer := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, "http://"+sharedSubdomain+".lazycloud.localhost:8082"+path, body))
		answer <- w.Code
	}()
	return answer
}

// waitingUnanswered waits until the edges publish one request as waiting
// and fails if the request is answered first.
func waitingUnanswered(t *testing.T, pool *pgxpool.Pool, answer <-chan int, which string) {
	t.Helper()
	testkit.Eventually(t, "the edge publishes the request "+which+" as waiting", func() bool {
		select {
		case code := <-answer:
			t.Fatalf("a request %s answered %d; want it to wait for a slot", which, code)
		default:
		}
		return waitingAtEdges(t, pool) == 1
	})
}

func answered(t *testing.T, answer <-chan int, want int, which string) {
	t.Helper()
	select {
	case code := <-answer:
		if code != want {
			t.Fatalf("a request %s answered %d; want %d", which, code, want)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatalf("no answer to a request %s; want %d", which, want)
	}
}

// waitingAtEdges is how many requests the edges publish as waiting for a
// slot.
func waitingAtEdges(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `select coalesce(sum(waiting), 0) from endpoint_loads`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An edge counts only its own requests on a container, so it sends a request
// to containers another edge's requests fill. However many of them refuse
// it, the request waits in line, is published as waiting so the planner
// scales, and is served once a slot frees.
func TestARequestWaitsWhileAnotherEdgesRequestsFillEveryContainer(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	const containers = 20
	sharedWorkload(t, pool, hostID, containers)
	first, second := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.connect(t, pool, first, hostID, containers+4)

	held := make([]<-chan int, containers)
	for n := range held {
		held[n] = calling(t, first, "/hold")
	}
	testkit.Eventually(t, "the first edge's requests fill every container", func() bool { return host.inFlight() == containers })
	waiting := calling(t, second, "/")
	waitingUnanswered(t, pool, waiting, "to an edge that had sent the full containers nothing")
	close(host.release)
	for _, answer := range held {
		answered(t, answer, http.StatusOK, "that held a slot")
	}
	answered(t, waiting, http.StatusOK, "that waited for a slot another edge's request held")
}

// max_pending_tasks bounds the requests waiting at every edge together: an
// edge turns a request away once its own line and the lines the other edges
// published reach it.
func TestMaxPendingTasksCountsTheRequestsWaitingAtEveryEdge(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	const maxPending = 2
	sharedWorkload(t, pool, hostID, 1)
	dbtest.Exec(t, pool, `update releases set spec = spec || jsonb_build_object('max_pending_tasks', $1::int)`, maxPending)
	first, second := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.connect(t, pool, first, hostID, 4)

	held := calling(t, first, "/hold")
	testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
	waiting := []<-chan int{calling(t, first, "/"), calling(t, second, "/")}
	testkit.Eventually(t, "each edge publishes its waiting request", func() bool { return waitingAtEdges(t, pool) == maxPending })
	for _, e := range []*Edge{first, second} {
		testkit.Eventually(t, "an edge with one of the two waiting requests turns the next away", func() bool {
			// A request the edge lets wait is withdrawn, so it does not
			// hold a place in the line for the next try.
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			return get(ctx, e, sharedSubdomain) == http.StatusTooManyRequests
		})
	}
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	for _, answer := range waiting {
		answered(t, answer, http.StatusOK, "that waited for the slot")
	}
}

// A host that keeps saying a container does not run there contradicts
// PostgreSQL, and waiting in line does not settle that: the request fails
// after a few tries instead of trying until its timeout.
func TestARequestFailsWhenItsContainersKeepNotRunningOnTheirHost(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 20)
	go func() { _ = e.Run(t.Context()) }()
	never := time.Now().Add(24 * time.Hour)
	for range 2 {
		parkStreams(t, e, hostID, func(ctx context.Context) hostproto.HostData_ForwardServer {
			return &restartingStream{answeringStream: answeringStream{ctx: ctx, heads: make(chan string, 1)}, back: never}
		})
	}

	answered(t, calling(t, e, "/"), http.StatusServiceUnavailable, "whose containers never ran on their host")
}

// A request's body is sent only once the host says the container took the
// request. A body the client sends once, here one far too long for the edge
// to keep, is therefore still whole after another edge's request filled the
// container: the request waits in line and is served with all of it.
func TestARequestWithAStreamedBodyWaitsWhileAnotherEdgesRequestFillsItsContainer(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	first, second := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.admits = true
	host.connect(t, pool, first, hostID, 4)

	held := calling(t, first, "/hold")
	testkit.Eventually(t, "the first edge's request fills the container", func() bool { return host.inFlight() == 1 })
	const size = 4 * shortBodyBytes
	waiting := posting(t, second, size)
	waitingUnanswered(t, pool, waiting, "with a streamed body, sent to a container another edge filled,")
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	answered(t, waiting, http.StatusOK, "with a streamed body that waited for the slot")
	if bodies, broke := host.served(); broke != "" || !slices.Contains(bodies, size) {
		t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want the %d-byte body whole, sent after the request was admitted",
			bodies, broke, size)
	}
}

// An agent from before admission reads the body as soon as it has the head
// and never says a request was admitted, so the edge sends it the body at
// once. A body short enough to keep is sent again after a refusal, as
// before; a long one is served when the container has room.
func TestAnAgentFromBeforeAdmissionIsSentTheBodyWithTheHead(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	first, second := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.connect(t, pool, first, hostID, 4)

	held := calling(t, first, "/hold")
	testkit.Eventually(t, "the first edge's request fills the container", func() bool { return host.inFlight() == 1 })
	const short, long = shortBodyBytes / 4, 4 * shortBodyBytes
	waiting := posting(t, second, short)
	waitingUnanswered(t, pool, waiting, "with a short body, refused by an agent that does not admit,")
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	answered(t, waiting, http.StatusOK, "with a short body that waited for the slot")
	for _, e := range []*Edge{first, second} {
		answered(t, posting(t, e, long), http.StatusOK, "with a long body to a free container of an agent that does not admit")
	}
	bodies, broke := host.served()
	if broke != "" || !slices.Contains(bodies, short) || len(bodies) != 4 || bodies[2] != long || bodies[3] != long {
		t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want none, %d, %d and %d, each sent with its head",
			bodies, broke, short, long, long)
	}
}

// A container whose supervisor is from before admission cannot say whether
// it takes a request before the body is sent: its agent says admitted at
// once and the container may refuse afterwards. A short body is one the
// edge read whole before the request took a slot, so the refused request
// is sent again and still waits.
func TestARequestRefusedAfterItWasAdmittedStillWaits(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	first, second := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.admits, host.oldContainers = true, true
	host.connect(t, pool, first, hostID, 4)

	held := calling(t, first, "/hold")
	testkit.Eventually(t, "the first edge's request fills the container", func() bool { return host.inFlight() == 1 })
	const short = shortBodyBytes / 4
	waiting := posting(t, second, short)
	waitingUnanswered(t, pool, waiting, "with a short body, refused by a container after its agent said admitted,")
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	answered(t, waiting, http.StatusOK, "with a short body that waited for the slot")
	if bodies, broke := host.served(); broke != "" || !slices.Contains(bodies, short) {
		t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want the %d-byte body whole", bodies, broke, short)
	}
}

// lineReads counts the reads of what the other edges published as waiting,
// and fails them while failing is set.
type lineReads struct {
	n       atomic.Int64
	failing atomic.Bool
}

func (r *lineReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "WaitingAtOtherEdges") {
		return ctx
	}
	r.n.Add(1)
	if r.failing.Load() {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func (*lineReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// countedBody is a request body that counts itself in read once any of it
// is read.
type countedBody struct {
	io.Reader
	read    *atomic.Int64
	counted bool
}

func (b *countedBody) Read(p []byte) (int, error) {
	if !b.counted {
		b.counted = true
		b.read.Add(1)
	}
	return b.Reader.Read(p)
}

// A request that has to wait is let into the line by what the other edges
// have published, so the line passes max_pending_tasks only by what arrives
// before an edge next publishes. A request that finds a free container
// reads nothing. Requests that come together share one read: a flood at a
// full line costs PostgreSQL a read per lineShare, not one per request,
// and once a read says the line is full a request is turned away before
// its body is read. The edge's own loops do not run here: no timer reads
// the line for it.
func TestRequestsAboutToWaitShareOneReadOfWhatTheOtherEdgesPublished(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	const maxPending = 2
	sharedWorkload(t, pool, hostID, 1)
	dbtest.Exec(t, pool, `update releases set spec = spec || jsonb_build_object('max_pending_tasks', $1::int)`, maxPending)
	var reads lineReads
	e := newTestEdge(t, dbtest.Traced(t, pool, &reads))
	host := newBoundedHost()
	host.park(t, e, hostID, 4)

	answered(t, calling(t, e, "/"), http.StatusOK, "to a free container")
	if n := reads.n.Load(); n != 0 {
		t.Fatalf("a request served by a free container read the line %d times; want none", n)
	}
	held := calling(t, e, "/hold")
	testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
	release := dbtest.One[uuid.UUID](t, pool, `
select w.active_release_id from workloads w join http_routes r on r.workload_id = w.id where r.subdomain = $1`, sharedSubdomain)
	if err := execution.NewExecution(pool).PublishEndpointLoads(t.Context(), uuid.New(), []execution.EndpointLoad{{Release: release, Waiting: maxPending}}, nil); err != nil {
		t.Fatal(err)
	}
	const callers, each = 4, 100
	var bodiesRead atomic.Int64
	began := time.Now()
	var flood sync.WaitGroup
	for range callers {
		flood.Go(func() {
			for range each {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+sharedSubdomain+".lazycloud.localhost:8082/",
					&countedBody{Reader: strings.NewReader("hello"), read: &bodiesRead})
				r.ContentLength = 5
				w := httptest.NewRecorder()
				e.ServeHTTP(w, r)
				if w.Code != http.StatusTooManyRequests {
					t.Errorf("a request that had to wait when another edge had published a full line answered %d; want 429", w.Code)
				}
			}
		})
	}
	flood.Wait()
	// One read serves for lineShare after it ends, so the reads are that far
	// apart, and each caller can have read one body before each of them.
	most := 1 + int64(time.Since(began)/lineShare)
	if n := reads.n.Load(); n < 1 || n > most {
		t.Fatalf("%d requests turned away at a full line in %s read the line %d times; want from 1 to %d, a read per %s",
			callers*each, time.Since(began), n, most, lineShare)
	}
	if n := bodiesRead.Load(); n > callers*most {
		t.Fatalf("the bodies of the %d requests turned away were read %d times; want at most %d, those that came before a read said the line was full",
			callers*each, n, callers*most)
	}
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
}

// The line is PostgreSQL's to tell, and a read of it can fail. A request
// that has to wait then counts what the other edges last said and waits,
// as it did when a timer read the line: it does not fail for the read.
func TestARequestWaitsWhenWhatTheOtherEdgesPublishedCannotBeRead(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	var reads lineReads
	reads.failing.Store(true)
	e := servingEdge(t, dbtest.Traced(t, pool, &reads))
	host := newBoundedHost()
	host.connect(t, pool, e, hostID, 4)

	held := calling(t, e, "/hold")
	testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
	waiting := calling(t, e, "/")
	waitingUnanswered(t, pool, waiting, "that had to wait while the other edges' line could not be read")
	if reads.n.Load() == 0 {
		t.Fatal("the request that had to wait did not read the line; the test injects nothing")
	}
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	answered(t, waiting, http.StatusOK, "that waited while the other edges' line could not be read")
}
