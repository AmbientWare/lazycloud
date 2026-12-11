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
// and refuse the rest as busy, as a supervisor does. A request to /hold
// keeps its slot until release is closed. Its agent is one from before
// admission unless admits is set: it reads a body as soon as it has the
// head and never says a request was admitted. With unconfirmed set its
// containers are from before admission: the agent has a held body sent
// without knowing whether the container takes the request.
type boundedHost struct {
	release     chan struct{}
	admits      bool
	unconfirmed bool
	mu          sync.Mutex
	serving     map[string]bool
	// bodies is the length of the body of each request served.
	bodies []int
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

// park keeps streams streams of the host parked at e.
func (h *boundedHost) park(t *testing.T, e *Edge, id uuid.UUID, streams int) {
	t.Helper()
	for range streams {
		parkStreams(t, e, id, func() hostproto.HostData_ForwardServer {
			return &boundedStream{ctx: t.Context(), host: h, headed: make(chan struct{}), sent: make(chan struct{})}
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
	// hold keeps the slot until the host releases it. admitted means the
	// container took the request. held means the edge keeps the body until
	// it is told so, which asked records.
	hold, admitted, held, asked bool
	received                    int
	answered                    int
}

func (s *boundedStream) Context() context.Context { return s.ctx }

func (s *boundedStream) Send(down *hostproto.ForwardDown) error {
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	switch body := down.GetBody().(type) {
	case *hostproto.ForwardDown_Head:
		s.container, s.hold, s.held = body.Head.GetContainerId(), body.Head.GetHttp().GetUri() == "/hold", body.Head.GetHeld()
		if s.held && !s.host.admits {
			s.host.breakLocked("it held the body of a request to an agent that does not admit")
		}
		if s.admitted = !s.host.serving[s.container]; s.admitted {
			s.host.serving[s.container] = true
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
	admit := (s.admitted || s.host.unconfirmed) && s.held && !s.asked
	s.asked = s.asked || admit
	s.host.mu.Unlock()
	if admit {
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Admitted{Admitted: &hostproto.Admitted{Unconfirmed: s.host.unconfirmed}}}, nil
	}
	s.answered++
	switch {
	case s.answered == 1 && !s.admitted:
		return hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY, "full"), nil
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
	case s.answered == 2 && s.admitted:
		s.host.mu.Lock()
		delete(s.host.serving, s.container)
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
		parkStreams(t, e, hostID, func() hostproto.HostData_ForwardServer {
			return &restartingStream{answeringStream: answeringStream{ctx: t.Context(), heads: make(chan string, 1)}, back: never}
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
	const size = 4 * unadmittedReplayBytes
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
	const short, long = unadmittedReplayBytes / 4, 4 * unadmittedReplayBytes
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

// A container started by an agent from before admission outlives that
// agent's update and cannot say whether it takes a request before the body
// is sent. Its agent has the edge send the body unconfirmed, and the
// container may refuse afterwards: the edge keeps a short body then, as for
// an agent from before admission, so the refused request still waits.
func TestARequestRefusedAfterAnUnconfirmedAdmissionStillWaits(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	first, second := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.admits, host.unconfirmed = true, true
	host.connect(t, pool, first, hostID, 4)

	held := calling(t, first, "/hold")
	testkit.Eventually(t, "the first edge's request fills the container", func() bool { return host.inFlight() == 1 })
	const short = unadmittedReplayBytes / 4
	waiting := posting(t, second, short)
	waitingUnanswered(t, pool, waiting, "with a short body, refused by a container that admitted it unconfirmed,")
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	answered(t, waiting, http.StatusOK, "with a short body that waited for the slot")
	if bodies, broke := host.served(); broke != "" || !slices.Contains(bodies, short) {
		t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want the %d-byte body whole", bodies, broke, short)
	}
}

// lineReads counts the statements that read or write the edges' published
// lines.
type lineReads struct{ n atomic.Int64 }

func (r *lineReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "endpoint_loads") {
		r.n.Add(1)
	}
	return ctx
}

func (*lineReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A request that has to wait is let into the line by what the other edges
// have published at that moment, so the line passes max_pending_tasks only
// by what arrives before an edge next publishes. A request that finds a
// free container reads nothing. The edge's own loops do not run here: no
// timer reads the line for it.
func TestARequestAboutToWaitCountsWhatTheOtherEdgesHavePublished(t *testing.T) {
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
	answered(t, calling(t, e, "/"), http.StatusTooManyRequests, "that had to wait when another edge had just published a full line")
	if n := reads.n.Load(); n != 1 {
		t.Fatalf("the request that was turned away read the line %d times; want once", n)
	}
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
}
