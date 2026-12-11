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
// returns once it is registered and knows the lead.
func servingEdge(t *testing.T, pool *pgxpool.Pool) (*Edge, *grpc.Server) {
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
	if _, err := e.readLead(t.Context()); err != nil {
		t.Fatal(err)
	}
	return e, relay
}

// boundedHost is a host whose container serves capacity requests at a time
// and refuses the rest as busy, as a supervisor does. A request to /hold
// keeps its slot until release is closed.
type boundedHost struct {
	capacity int
	release  chan struct{}
	mu       sync.Mutex
	serving  int
	refused  int
}

func (h *boundedHost) inFlight() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.serving
}

func (h *boundedHost) refusals() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refused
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
	held, admitted bool
	answered       int
}

func (s *boundedStream) Context() context.Context { return s.ctx }

func (s *boundedStream) Send(down *hostproto.ForwardDown) error {
	head := down.GetHead()
	if head == nil {
		return nil
	}
	s.held = head.GetHttp().GetUri() == "/hold"
	s.host.mu.Lock()
	if s.admitted = s.host.serving < s.host.capacity; s.admitted {
		s.host.serving++
	} else {
		s.host.refused++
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
		s.host.serving--
		s.host.mu.Unlock()
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}, nil
	}
	return nil, io.EOF
}

const sharedSubdomain = "web-0123abcd"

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

// With two edges a container's slots and a release's waiting line are
// shared: requests past the capacity wait for a slot whichever edge they
// reach, and max_pending_tasks bounds the requests waiting at both.
func TestEdgesShareAContainersSlotsAndAReleasesWaitingLine(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	const maxPending = 2
	routedWorkload(t, pool, hostID, sharedSubdomain, 1, 1)
	if _, err := pool.Exec(t.Context(), `update releases set spec = spec || jsonb_build_object('max_pending_tasks', $1::int)`, maxPending); err != nil {
		t.Fatal(err)
	}
	first, _ := servingEdge(t, pool)
	second, _ := servingEdge(t, pool)
	host := &boundedHost{capacity: 1, release: make(chan struct{})}
	host.connect(t, pool, first, hostID, 4)

	held := calling(t, first, "/hold")
	testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
	waiting := []<-chan int{calling(t, second, "/"), calling(t, first, "/")}
	testkit.Eventually(t, "the requests at both edges wait in one line", func() bool { return waitingAtEdges(t, pool) == maxPending })
	for _, e := range []*Edge{first, second} {
		answered(t, calling(t, e, "/"), http.StatusTooManyRequests, "past max_pending_tasks while the slot is held")
	}
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	for _, answer := range waiting {
		answered(t, answer, http.StatusOK, "that waited for the slot")
	}
}

// A request waiting for a slot outlasts the lead it asked. The edge that
// leads next did not admit the request holding the slot, so the host turns
// the waiting one away as busy until the slot frees; however often that
// happens, the request waits on and is served.
func TestARequestWaitingForASlotOutlastsTheLeadItAsked(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(t *testing.T, pool *pgxpool.Pool, leadRelay *grpc.Server, other *Edge){
		"its relay stops answering": func(_ *testing.T, _ *pgxpool.Pool, leadRelay *grpc.Server, _ *Edge) {
			leadRelay.Stop()
		},
		"another edge is read as the lead": func(t *testing.T, pool *pgxpool.Pool, _ *grpc.Server, other *Edge) {
			if _, err := pool.Exec(t.Context(), `update edge_lead set edge_id = $1`, other.id); err != nil {
				t.Fatal(err)
			}
			if _, err := other.readLead(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			const manyRefusals = 20
			routedWorkload(t, pool, hostID, sharedSubdomain, 1, 1)
			_, leadRelay := servingEdge(t, pool)
			other, _ := servingEdge(t, pool)
			host := &boundedHost{capacity: 1, release: make(chan struct{})}
			host.connect(t, pool, other, hostID, 4)

			held := calling(t, other, "/hold")
			testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
			waiting := calling(t, other, "/")
			testkit.Eventually(t, "the second request waits at the lead", func() bool { return waitingAtEdges(t, pool) == 1 })
			lose(t, pool, leadRelay, other)
			testkit.Eventually(t, "the host turns the waiting request away many times", func() bool {
				select {
				case code := <-waiting:
					t.Fatalf("the waiting request answered %d while the slot was held; want it to wait for the slot", code)
				default:
				}
				return host.refusals() >= manyRefusals
			})
			close(host.release)
			answered(t, held, http.StatusOK, "that held the slot")
			answered(t, waiting, http.StatusOK, "that waited for the slot across the change of lead")
		})
	}
}
