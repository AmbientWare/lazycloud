package edge

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/metadata"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const sharedHost = sharedSubdomain + ".lazycloud.localhost:8082"

// listening serves e on connections, as the server does. The tests here
// turn on what the HTTP server does with a connection: when it watches for
// a client that left, what a read deadline ends, how it answers Expect. A
// recorder does none of that.
func listening(t *testing.T, e *Edge) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(e)
	server.Config.ConnContext = ConnContext
	server.Start()
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
	})
	return server
}

type caller struct {
	net.Conn
	answers *bufio.Reader
}

func dial(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func start(t *testing.T, server *httptest.Server, raw string) *caller {
	t.Helper()
	conn := dial(t, server.Listener.Addr().String())
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	return &caller{Conn: conn, answers: bufio.NewReader(conn)}
}

func (c *caller) next(t *testing.T, which string) (int, io.Reader) {
	t.Helper()
	resp, err := http.ReadResponse(c.answers, nil)
	if err != nil {
		t.Fatalf("no answer to a request %s: %v", which, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp.StatusCode, resp.Body
}

func (c *caller) leave(t *testing.T) {
	t.Helper()
	if err := c.Conn.(*net.TCPConn).SetLinger(0); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func (c *caller) endSending(t *testing.T) {
	t.Helper()
	if err := c.Conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
}

func singleSlotServer(t *testing.T, admits bool) (*pgxpool.Pool, *boundedHost, *Edge, *httptest.Server) {
	t.Helper()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	e := servingEdge(t, pool)
	host := newBoundedHost()
	host.admits = admits
	host.connect(t, pool, e, hostID, 4)
	return pool, host, e, listening(t, e)
}

func workloadHost(t *testing.T) (host *boundedHost, e *Edge, server *httptest.Server, address string) {
	t.Helper()
	_, host, e, server = singleSlotServer(t, true)
	return host, e, server, sharedHost
}

func portHost(t *testing.T) (host *boundedHost, e *Edge, server *httptest.Server, address string) {
	t.Helper()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	_, container := portContainer(t, pool, hostID, "pod")
	e = newTestEdge(t, pool)
	host = newBoundedHost()
	host.park(t, e, hostID, 4)
	return host, e, listening(t, e), strings.TrimPrefix(e.ContainerPortURL(container, podFixturePort), "http://")
}

// toldToContinue waits for the edge's 100 Continue to a request sent with
// Expect. The server sends it when the edge first reads the request's
// body, so from then on a read of the body is in flight.
func (c *caller) toldToContinue(t *testing.T, which string) {
	t.Helper()
	if status, _ := c.next(t, which); status != http.StatusContinue {
		t.Fatalf("a request %s was first answered %d; want 100 Continue, as the edge reads its body", which, status)
	}
}

func TestAStreamedBodySentOverAConnectionWaitsForASlotAndArrivesWhole(t *testing.T) {
	t.Parallel()
	const size = 4 * shortBodyBytes
	for _, row := range []struct {
		name string
		body func() io.Reader
	}{
		{"a body of a declared length", func() io.Reader { return bytes.NewReader(make([]byte, size)) }},
		// A reader of no known length is sent chunked.
		{"a body sent chunked", func() io.Reader { return io.MultiReader(bytes.NewReader(make([]byte, size))) }},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			first, second := servingEdge(t, pool), servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = true
			host.connect(t, pool, first, hostID, 4)
			server := listening(t, second)

			held := calling(t, first, answerOnRelease)
			testkit.Eventually(t, "the first edge's request fills the container", func() bool { return host.inFlight() == 1 })
			waiting := make(chan int, 1)
			go func() {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/", row.body())
				if err != nil {
					t.Error(err)
					return
				}
				req.Host = sharedHost
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_ = resp.Body.Close()
				waiting <- resp.StatusCode
			}()
			waitingUnanswered(t, pool, waiting, "with "+row.name+", sent over a connection to a container another edge filled,")
			close(host.release)
			answered(t, held, http.StatusOK, "that held the slot")
			answered(t, waiting, http.StatusOK, "with "+row.name+" that waited for the slot")
			if bodies, broke := host.served(); broke != "" || !slices.Contains(bodies, size) {
				t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want the %d-byte body whole, sent after the request was admitted",
					bodies, broke, size)
			}
		})
	}
}

// multiplexing serves e behind a proxy that carries every request on one
// HTTP/2 connection and is sent more of it only as it reads, as the
// Cloudflare tunnel is, and returns a client of that one connection.
func multiplexing(t *testing.T, e *Edge) (*httptest.Server, *http.Client) {
	t.Helper()
	target, err := url.Parse(listening(t, e).URL)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewUnstartedServer(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
		},
		FlushInterval: -1,
	})
	front.Config.Protocols = &http.Protocols{}
	front.Config.Protocols.SetUnencryptedHTTP2(true)
	front.Start()
	transport := &http.Transport{Protocols: &http.Protocols{}}
	transport.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		front.CloseClientConnections()
		front.Close()
	})
	return front, &http.Client{Transport: transport}
}

func TestStreamedBodiesWaitingForASlotOverOneSharedConnectionAreEachServed(t *testing.T) {
	t.Parallel()
	pool, host, e, _ := singleSlotServer(t, true)
	front, client := multiplexing(t, e)

	held := calling(t, e, answerOnRelease)
	testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
	const uploads, size = 4, 16 << 20
	waiting := make(chan int, uploads)
	for range uploads {
		go func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, front.URL+"/", io.MultiReader(bytes.NewReader(make([]byte, size))))
			if err != nil {
				t.Error(err)
				return
			}
			req.Host = sharedHost
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
			waiting <- resp.StatusCode
		}()
	}
	testkit.Eventually(t, "every upload waits for the slot", func() bool { return waitingAtEdges(t, pool) == uploads })
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	for range uploads {
		answered(t, waiting, http.StatusOK, "with a streamed body that waited for the slot over a connection other waiting uploads share")
	}
	bodies, broke := host.served()
	whole := 0
	for _, n := range bodies {
		if n == size {
			whole++
		}
	}
	if broke != "" || whole != uploads {
		t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want %d bodies of %d bytes", bodies, broke, uploads, size)
	}
}

func TestRequestRecordsSurvivePathsThatCannotBeStoredVerbatim(t *testing.T) {
	t.Parallel()
	pool, _, e, _ := singleSlotServer(t, true)
	for _, path := range []string{"/" + strings.Repeat("é", 1024), "/a%00b", "/c%FFd", "/ordinary"} {
		answered(t, requesting(t, e, http.MethodGet, path, nil), http.StatusOK, "for a path the edge records")
	}
	testkit.Eventually(t, "every request is recorded", func() bool {
		return booked(t, pool).Records == 4
	})
}

func TestADeclaredBodyThatIsNotSentTakesNoSlot(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		admits bool
	}{
		{"to a host that admits", true},
		{"to a host from before admission", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			_, host, e, server := singleSlotServer(t, row.admits)

			late := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n")
			late.toldToContinue(t, "that declares a short body")
			answered(t, calling(t, e, "/"), http.StatusOK, "to the one container while another request's declared body had not come")
			if _, err := io.WriteString(late, "hello"); err != nil {
				t.Fatal(err)
			}
			if status, _ := late.next(t, "whose body came late"); status != http.StatusOK {
				t.Fatalf("the request whose body came late answered %d; want 200", status)
			}
			if bodies, broke := host.served(); broke != "" || !slices.Contains(bodies, 5) {
				t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want the 5-byte body whole", bodies, broke)
			}
		})
	}
}

func TestAnAnswerBeforeTheBodyOfItsRequestReachesTheClient(t *testing.T) {
	t.Parallel()
	const expect = "Expect: 100-continue\r\n"
	for _, row := range []struct {
		name, expect string
		serve        func(*testing.T) (*boundedHost, *Edge, *httptest.Server, string)
	}{
		{"a workload's, to a body sent with Expect", expect, workloadHost},
		{"a port's, to a body sent as it is", "", portHost},
		{"a port's, to a body sent with Expect", expect, portHost},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			host, e, server, address := row.serve(t)
			// Too long to be read before the request is sent on, and short
			// enough that a server that reads what is left of a body before
			// it answers would wait for it.
			stalled := start(t, server, fmt.Sprintf("POST "+string(answerEarly)+" HTTP/1.1\r\nHost: %s\r\n%sContent-Length: %d\r\n\r\n", address, row.expect, 2*shortBodyBytes))
			if row.expect != "" {
				stalled.toldToContinue(t, "sent with Expect")
			}
			close(host.release)
			status, body := stalled.next(t, "answered before its body came")
			if status != http.StatusUnauthorized {
				t.Fatalf("the request answered %d; want the container's 401", status)
			}
			if _, err := io.Copy(io.Discard, body); err != nil {
				t.Fatalf("the container's answer broke off: %v; want it whole", err)
			}
			testkit.Eventually(t, "the host has the container back", func() bool { return host.inFlight() == 0 })
			w := httptest.NewRecorder()
			e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("the container answered %d after the early answer; want 200", w.Code)
			}
		})
	}
}

func TestACallersExpectAndAdmissionHeadersStayAtTheEdge(t *testing.T) {
	t.Parallel()
	_, host, _, server := singleSlotServer(t, true)

	own := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\nExpect: 100-continue\r\n"+hostproto.AdmitHeader+": 1\r\nX-Mine: kept\r\nContent-Length: 5\r\n\r\nhello")
	own.toldToContinue(t, "with a caller's Expect and admission headers")
	if status, _ := own.next(t, "with a caller's Expect and admission headers"); status != http.StatusOK {
		t.Fatalf("the request answered %d; want 200", status)
	}
	sent := host.sent(t)
	if sent.Get("Expect") != "" || sent.Get(hostproto.AdmitHeader) != "" || sent.Get("X-Mine") != "kept" {
		t.Fatalf("the host was sent Expect %q, %s %q and X-Mine %q; want neither of the first two and the caller's own header kept",
			sent.Get("Expect"), hostproto.AdmitHeader, sent.Get(hostproto.AdmitHeader), sent.Get("X-Mine"))
	}
}

func TestAWaitingRequestLeavesTheLineWhenItsClientLeaves(t *testing.T) {
	t.Parallel()
	part := fmt.Sprintf("Content-Length: %d\r\n\r\npart", 4*shortBodyBytes)
	for _, row := range []struct {
		name, rest string
		leave      func(*caller, *testing.T)
		answer     int
	}{
		{"no body", "\r\n", (*caller).endSending, apitypes.StatusClientClosed},
		{"a short body, sent whole", "Content-Length: 5\r\n\r\nhello", (*caller).endSending, apitypes.StatusClientClosed},
		{"a body without a length, sent whole", "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n", (*caller).endSending, apitypes.StatusClientClosed},
		{"a long body, sent in part", part, (*caller).endSending, http.StatusBadRequest},
		{"a long body, sent in part by a client that resets", part, (*caller).leave, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool, host, e, server := singleSlotServer(t, true)

			held := calling(t, e, answerOnRelease)
			testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
			client := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\n"+row.rest)
			testkit.Eventually(t, "the edge publishes the request as waiting", func() bool { return waitingAtEdges(t, pool) == 1 })
			row.leave(client, t)
			testkit.Eventually(t, "the request whose client left is out of the line while the container is still full", func() bool {
				return waitingAtEdges(t, pool) == 0
			})
			if row.answer != 0 {
				status, _ := client.next(t, "whose client left the line")
				recorded := testkit.Await(t, "the request is recorded", func() (bookedConnection, bool) {
					b := booked(t, pool)
					return b, b.Records == 1
				})
				if status != row.answer || recorded.Status != row.answer {
					t.Fatalf("a request with %s whose client left was answered %d and recorded as %d; want %d", row.name, status, recorded.Status, row.answer)
				}
			}
			close(host.release)
			answered(t, held, http.StatusOK, "that held the slot")
			if bodies, broke := host.served(); broke != "" || !slices.Equal(bodies, []int{0}) {
				t.Fatalf("the container served requests with bodies of %v bytes and the edge broke the protocol by %q; want only the request that held it, not the one whose client left",
					bodies, broke)
			}
		})
	}
}

func TestAnAnswerThatEndedItsRequestsBodyIsOverWhenTheClientLeaves(t *testing.T) {
	t.Parallel()
	host, _, server, address := portHost(t)
	stalled := start(t, server, fmt.Sprintf("POST "+string(answerEarlyNeverEnds)+" HTTP/1.1\r\nHost: %s\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", address, 4*shortBodyBytes))
	stalled.toldToContinue(t, "to a port, sent with Expect")
	close(host.release)
	if status, _ := stalled.next(t, "to a port, answered before its body came,"); status != http.StatusUnauthorized {
		t.Fatalf("the request answered %d; want the port's 401", status)
	}
	if host.inFlight() != 1 {
		t.Fatal("the port's container no longer has the request whose answer has not ended; want it to hold the request while the client reads")
	}
	stalled.endSending(t)
	testkit.Eventually(t, "the host has the container back once the client left", func() bool { return host.inFlight() == 0 })
}

func TestABodyItsCallerBreaksIsAnswered400(t *testing.T) {
	t.Parallel()
	long := fmt.Sprintf("Expect: 100-continue\r\nContent-Length: %d\r\n\r\n", 4*shortBodyBytes)
	for _, row := range []struct {
		name, head, sent string
		continued, reset bool
	}{
		{name: "a streamed body that breaks its framing", head: "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\nnot a chunk\r\n"},
		{name: "a short body that ends before its declared length", head: "Content-Length: 5\r\n\r\nhel"},
		{name: "a streamed body that ends before its declared length", head: long, sent: "hel", continued: true},
		{name: "a streamed body whose connection is reset", head: long, sent: "hel", continued: true, reset: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool, host, e, server := singleSlotServer(t, true)

			broken := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\n"+row.head)
			if row.continued {
				broken.toldToContinue(t, "with a streamed body")
			}
			if _, err := io.WriteString(broken, row.sent); err != nil {
				t.Fatal(err)
			}
			if row.reset {
				broken.leave(t)
			} else {
				if !strings.Contains(row.head, "chunked") {
					broken.endSending(t)
				}
				if status, _ := broken.next(t, "with "+row.name); status != http.StatusBadRequest {
					t.Fatalf("a request with %s answered %d; want 400", row.name, status)
				}
			}
			recorded := testkit.Await(t, "the request is recorded", func() (bookedConnection, bool) {
				b := booked(t, pool)
				return b, b.Records == 1
			})
			if recorded.Status != http.StatusBadRequest {
				t.Fatalf("a request with %s is recorded with status %d; want 400", row.name, recorded.Status)
			}
			testkit.Eventually(t, "the host has the container back", func() bool { return host.inFlight() == 0 })
			answered(t, calling(t, e, "/"), http.StatusOK, "to the container after the body its caller broke")
		})
	}
}

func TestABodyCutShortWhileItsPodStartsIsAnswered400(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	_, container := portContainer(t, pool, dbtest.NewHost(t, pool, 4000, 1<<32), "pod")
	dbtest.Exec(t, pool, "update containers set state = 'starting' where id = $1", container)
	e := newTestEdge(t, pool)
	address := strings.TrimPrefix(e.ContainerPortURL(container, podFixturePort), "http://")
	client := start(t, listening(t, e), fmt.Sprintf("POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\npart", address, 4*shortBodyBytes))
	client.endSending(t)
	if status, _ := client.next(t, "whose body ended early while its pod started"); status != http.StatusBadRequest {
		t.Fatalf("a request whose body ended early while its pod started answered %d; want 400", status)
	}
}

func TestARequestThatFailsPastTheEdgeWhileItsBodyIsStillSentAnswersUnavailable(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		answer hostAnswer
		serve  func(*testing.T) (*boundedHost, *Edge, *httptest.Server, string)
	}{
		{"a workload whose host's stream fails", loseOnRelease, workloadHost},
		{"a port whose container fails the request", failOnRelease, portHost},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			host, _, server, address := row.serve(t)
			sending := start(t, server, fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", row.answer, address, 4*shortBodyBytes))
			sending.toldToContinue(t, "whose body is still being sent")
			close(host.release)
			if status, _ := sending.next(t, "that failed past the edge while its body was still being sent"); status != http.StatusServiceUnavailable {
				t.Fatalf("a request that failed past the edge while its body was still being sent answered %d; want 503", status)
			}
		})
	}
}

func TestARequestIsSentOnceWhenItsHostIsLostBeforeTheAnswer(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	holding, relaying := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.connect(t, pool, holding, hostID, 4)
	close(host.release)
	for sent, row := range []struct {
		name string
		edge *Edge
	}{{"at the edge that holds its connection", holding}, {"at an edge that relays to it", relaying}} {
		answered(t, calling(t, row.edge, loseOnRelease), http.StatusServiceUnavailable, row.name)
		host.mu.Lock()
		heads := len(host.heads)
		host.mu.Unlock()
		if heads != sent+1 {
			t.Fatalf("a request %s was sent to the host %d times; want once", row.name, heads-sent)
		}
	}
}

func TestARequestWaitsForAHostWhoseServerIsGoneToConnectToAnother(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	gone := testkit.Listen(t)
	dbtest.Exec(t, pool, `
with e as (insert into edges (id, relay_address, token_sha256, expires_at)
           values (gen_random_uuid(), $2, sha256('gone'), now() + interval '1 hour') returning id)
insert into host_data_links (host_id, edge_id, admits) select $1, id, true from e`, hostID, gone.Addr().String())
	relaying, other := servingEdge(t, pool), servingEdge(t, pool)
	request := start(t, listening(t, relaying), fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s\r\n\r\n", sharedHost))
	dialed, err := gone.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = dialed.Close()
	_ = gone.Close()
	host := newBoundedHost()
	host.connect(t, pool, other, hostID, 4)
	close(host.release)
	if status, _ := request.next(t, "whose host was changing servers"); status != http.StatusOK {
		t.Fatalf("a request whose host was changing servers answered %d; want 200", status)
	}
}

type hostProgram struct {
	stop                     context.CancelFunc
	listenEnded, streamEnded chan struct{}
}

func (h *boundedHost) program(t *testing.T, e *Edge, id uuid.UUID, name string) *hostProgram {
	t.Helper()
	s := e.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(id), true })
	ctx, stop := context.WithCancel(t.Context())
	p := &hostProgram{stop: stop, listenEnded: make(chan struct{}), streamEnded: make(chan struct{})}
	listen := &fakeListen{ctx: ctx, registered: make(chan struct{})}
	go func() {
		defer close(p.listenEnded)
		_ = s.Listen(&hostproto.ListenRequest{Id: name}, listen)
	}()
	testkit.Receive(t, "the edge registers the program's Listen", listen.registered)
	go func() {
		defer close(p.streamEnded)
		_ = s.Forward(h.named(t, name))
	}()
	testkit.Eventually(t, "the program parks a stream", func() bool {
		e.hosts.mu.Lock()
		defer e.hosts.mu.Unlock()
		return slices.ContainsFunc(e.hosts.poolLocked(id).idle, func(p *parkedStream) bool { return p.listen == name })
	})
	return p
}

func (h *boundedHost) named(t *testing.T, listen string) *boundedStream {
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(hostproto.ListenMetadata, listen))
	return &boundedStream{ctx: ctx, host: h, headed: make(chan struct{}), sent: make(chan struct{})}
}

// midRenewal holds e's renewal where it has read its hosts and not yet
// written their links.
func midRenewal(t *testing.T, pool *pgxpool.Pool, e *Edge) (finish func()) {
	t.Helper()
	held, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Rollback(context.WithoutCancel(t.Context())) })
	if _, err := held.Exec(t.Context(), "lock table hosts in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		e.renew(t.Context())
	}()
	testkit.Eventually(t, "the renewal waits to write its hosts' links", func() bool {
		var waits bool
		if err := pool.QueryRow(t.Context(), `select exists (select 1 from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock' and query like '%RestateHostLinks%')`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		return waits
	})
	return func() {
		if err := held.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		testkit.Receive(t, "the renewal ends", renewed)
	}
}

func TestAHostWhoseProgramIsReplacedIsReachedThroughTheNext(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name                      string
		shared, reconnect, renews bool
	}{
		{name: "at the server the one before was at", shared: true},
		{name: "at another server"},
		{name: "at another server while the one before had to connect again", reconnect: true},
		{name: "at another server while the one before renews its registration", renews: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			first := servingEdge(t, pool)
			second := first
			if !row.shared {
				second = servingEdge(t, pool)
			}
			host := newBoundedHost()
			close(host.release)
			before := host.program(t, first, hostID, "before")
			next := host.program(t, second, hostID, "next")
			if row.reconnect {
				before.stop()
				testkit.Receive(t, "the program before loses its connection", before.listenEnded)
				first = servingEdge(t, pool)
				before = host.program(t, first, hostID, "before")
			}
			finishRenewal := func() {}
			if row.renews {
				finishRenewal = midRenewal(t, pool, first)
			}
			before.stop()
			testkit.Receive(t, "the Listen of the program before ends", before.listenEnded)
			finishRenewal()
			testkit.Receive(t, "the idle stream of the program before ends with its Listen", before.streamEnded)
			select {
			case <-next.streamEnded:
				t.Fatal("the next program's idle stream ended with the Listen of the one before")
			default:
			}
			if !linked(t, pool, hostID, second) {
				t.Fatal("no other server finds the host at the one its next program listens at")
			}
			answered(t, calling(t, servingEdge(t, pool), "/"), http.StatusOK, "as the host's program was replaced "+row.name)
			late := make(chan struct{})
			go func() {
				defer close(late)
				_ = first.DataServer(func(context.Context) (compute.HostID, bool) { return compute.HostID(hostID), true }).Forward(host.named(t, "before"))
			}()
			testkit.Receive(t, "a stream that names a Listen that ended ends at once", late)
		})
	}
}

func TestARequestWaitingAtAServerThatLeavesFollowsItsHost(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		send func(t *testing.T, leaving, another *Edge, host uuid.UUID) <-chan int
	}{
		{"to a workload", func(t *testing.T, leaving, _ *Edge, _ uuid.UUID) <-chan int {
			return calling(t, leaving, "/")
		}},
		{"to a container, through another server", func(t *testing.T, _, another *Edge, host uuid.UUID) <-chan int {
			answer := make(chan int, 1)
			go func() {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("a body"))
				resp, err := another.RoundTrip(t.Context(), host, uuid.New(), req)
				if err != nil {
					t.Log(err)
					answer <- http.StatusServiceUnavailable
					return
				}
				_ = resp.Body.Close()
				answer <- resp.StatusCode
			}()
			return answer
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			leaving, another := servingEdge(t, pool), servingEdge(t, pool)
			host := newBoundedHost()
			close(host.release)
			host.connect(t, pool, leaving, hostID, 0)
			answer := row.send(t, leaving, another, hostID)
			select {
			case <-host.streamsWanted:
			case <-time.After(testkit.WaitLimit):
				t.Fatal("the request does not wait for a stream of its host")
			}
			leaving.Shutdown()
			host.connect(t, pool, servingEdge(t, pool), hostID, 4)
			answered(t, answer, http.StatusOK, row.name+" whose server left")
		})
	}
}

func TestAnEndpointsFailedAnswerIsRetriedOnlyWhenItsPolicyRetriesUserErrors(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name, policy string
		sent         int
	}{
		{"every kind of failure", `{"max_attempts": 2}`, 2},
		{"user errors", `{"max_attempts": 2, "retry_on": ["user_error"]}`, 2},
		{"lost attempts only", `{"max_attempts": 2, "retry_on": ["lost"]}`, 1},
		{"after longer than the request has left", `{"max_attempts": 2, "delay_seconds": 86400}`, 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			dbtest.Exec(t, pool, `
with k as (update workloads set kind = 'endpoint')
update releases set spec = spec || jsonb_build_object('http', '{"kind": "endpoint", "route": "/early", "methods": ["GET"]}'::jsonb, 'retry_policy', $1::jsonb)`, row.policy)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.connect(t, pool, e, hostID, 4)
			close(host.release)
			answered(t, calling(t, e, answerEarly), http.StatusUnauthorized, "that failed")
			host.mu.Lock()
			defer host.mu.Unlock()
			if host.admitted != row.sent {
				t.Fatalf("a failed request to an endpoint that retries %s ran %d times; want %d", row.name, host.admitted, row.sent)
			}
		})
	}
}

func TestARequestPastItsTimeoutIsToldWhetherItReachedAContainer(t *testing.T) {
	t.Parallel()
	for _, row := range []struct{ name, change string }{
		{"a container that does not answer", "select 1"},
		{"no container", "delete from containers"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			dbtest.OwnWorkspaces(t, pool)
			dbtest.Exec(t, pool, `update releases set spec = spec || '{"timeout_seconds": 1}'`)
			dbtest.Exec(t, pool, row.change)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.connect(t, pool, e, hostID, 2)
			w := httptest.NewRecorder()
			e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+sharedHost+string(answerOnRelease), nil))
			host.mu.Lock()
			defer host.mu.Unlock()
			// On a slow machine the timeout can pass before the request is sent on.
			want := "no container became ready"
			if len(host.heads) > 0 {
				want = "did not answer"
			}
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), want) {
				t.Fatalf("a request sent to %d containers by its timeout answered %d %s; want 503 saying %q", len(host.heads), w.Code, w.Body, want)
			}
		})
	}
}

func TestAnAnswerThatBreaksOffNeverEndsAsAWholeOne(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name, request string
		closes        bool
	}{
		{"the host's stream failing while the body is still being sent",
			fmt.Sprintf("POST "+string(answerEarlyThenLost)+" HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\npart", sharedHost, 4*shortBodyBytes), false},
		{"its client closing its end of the connection", "GET " + string(answerEarlyNeverEnds) + " HTTP/1.1\r\nHost: " + sharedHost + "\r\n\r\n", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			_, host, _, server := singleSlotServer(t, true)

			client := start(t, server, row.request)
			testkit.Eventually(t, "the container has the request", func() bool { return host.inFlight() == 1 })
			close(host.release)
			status, body := client.next(t, "answered before its end")
			if status != http.StatusUnauthorized {
				t.Fatalf("the request answered %d; want the workload's 401", status)
			}
			if row.closes {
				client.endSending(t)
			}
			if _, err := io.Copy(io.Discard, body); err == nil {
				t.Fatalf("an answer broken off by %s reached the client as a whole one; want its connection dropped", row.name)
			}
		})
	}
}
