package edge

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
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
// keeps its slot until release is closed.
type boundedHost struct {
	release chan struct{}
	mu      sync.Mutex
	serving map[string]bool
}

func newBoundedHost() *boundedHost {
	return &boundedHost{release: make(chan struct{}), serving: map[string]bool{}}
}

func (h *boundedHost) inFlight() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.serving)
}

// connect holds the host's data connection at e with streams parked.
func (h *boundedHost) connect(t *testing.T, pool *pgxpool.Pool, e *Edge, id uuid.UUID, streams int) {
	t.Helper()
	for range streams {
		parkStreams(t, e, id, func() hostproto.HostData_ForwardServer {
			return &boundedStream{ctx: t.Context(), host: h, headed: make(chan struct{})}
		})
	}
	s := e.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(id), true })
	listening := make(chan struct{})
	go func() {
		defer close(listening)
		_ = s.Listen(&hostproto.ListenRequest{}, &fakeListen{ctx: t.Context()})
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
	ctx            context.Context
	host           *boundedHost
	headed         chan struct{}
	container      string
	held, admitted bool
	answered       int
}

func (s *boundedStream) Context() context.Context { return s.ctx }

func (s *boundedStream) Send(down *hostproto.ForwardDown) error {
	head := down.GetHead()
	if head == nil {
		return nil
	}
	s.container, s.held = head.GetContainerId(), head.GetHttp().GetUri() == "/hold"
	s.host.mu.Lock()
	if s.admitted = !s.host.serving[s.container]; s.admitted {
		s.host.serving[s.container] = true
	}
	s.host.mu.Unlock()
	close(s.headed)
	return nil
}

func (s *boundedStream) Recv() (*hostproto.ForwardUp, error) {
	select {
	case <-s.headed:
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
	s.answered++
	switch {
	case s.answered == 1 && !s.admitted:
		return hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY, "full"), nil
	case s.answered == 1:
		if s.held {
			select {
			case <-s.host.release:
			case <-s.ctx.Done():
				return nil, s.ctx.Err()
			}
		}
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
	answer := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+sharedSubdomain+".lazycloud.localhost:8082"+path, nil))
		answer <- w.Code
	}()
	return answer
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
	testkit.Eventually(t, "the second edge publishes its request as waiting", func() bool {
		select {
		case code := <-waiting:
			t.Fatalf("a request to an edge that had sent the full containers nothing answered %d; want it to wait for a slot", code)
		default:
		}
		return waitingAtEdges(t, pool) == 1
	})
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
