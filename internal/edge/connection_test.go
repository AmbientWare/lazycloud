package edge

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// sharedHost is the Host of a request for the shared workload.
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

// caller is a client's connection to the edge.
type caller struct {
	net.Conn
	answers *bufio.Reader
}

// start opens a connection to server and writes raw: a request, or the
// start of one.
func start(t *testing.T, server *httptest.Server, raw string) *caller {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
		t.Fatal(err)
	}
	return &caller{Conn: conn, answers: bufio.NewReader(conn)}
}

// next reads the next response on the connection and returns its status
// and its body, still to be read.
func (c *caller) next(t *testing.T, which string) (int, io.Reader) {
	t.Helper()
	resp, err := http.ReadResponse(c.answers, nil)
	if err != nil {
		t.Fatalf("no answer to a request %s: %v", which, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp.StatusCode, resp.Body
}

// leave resets the connection.
func (c *caller) leave(t *testing.T) {
	t.Helper()
	if err := c.Conn.(*net.TCPConn).SetLinger(0); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

// endSending closes the client's end of the connection, which stays open
// for an answer.
func (c *caller) endSending(t *testing.T) {
	t.Helper()
	if err := c.Conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
}

// portHost is a host with one ready container of a pod, its streams parked
// at an edge that serves connections, and the Host of the pod's port.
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

// A body the client sends once is sent to the host only after the host
// says the container took the request. Over a connection, with a body of
// no declared length: the request another edge's request keeps out of the
// container waits in line with its body unread, and is served with all of
// it.
func TestAStreamedBodySentOverAConnectionWaitsForASlotAndArrivesWhole(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	first, second := servingEdge(t, pool), servingEdge(t, pool)
	host := newBoundedHost()
	host.admits = true
	host.connect(t, pool, first, hostID, 4)
	server := listening(t, second)

	held := calling(t, first, "/hold")
	testkit.Eventually(t, "the first edge's request fills the container", func() bool { return host.inFlight() == 1 })
	const size = 4 * shortBodyBytes
	waiting := make(chan int, 1)
	go func() {
		// A reader of no known length is sent chunked.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/", io.MultiReader(bytes.NewReader(make([]byte, size))))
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
	waitingUnanswered(t, pool, waiting, "with a streamed body, sent over a connection to a container another edge filled,")
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	answered(t, waiting, http.StatusOK, "with a streamed body that waited for the slot")
	if bodies, broke := host.served(); broke != "" || !slices.Contains(bodies, size) {
		t.Fatalf("the container was sent bodies of %v bytes and the edge broke the protocol by %q; want the %d-byte body whole, sent after the request was admitted",
			bodies, broke, size)
	}
}

// The server watches a connection for a client that left only once the
// request's body is read to its end. A short body is read before the
// request waits, so a request whose client leaves while it waits leaves
// the line then: it holds no place against max_pending_tasks, is not
// published as demand, and is not run when a slot frees.
func TestARequestWithAShortBodyLeavesTheLineWhenItsClientLeaves(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	e := servingEdge(t, pool)
	host := newBoundedHost()
	host.admits = true
	host.connect(t, pool, e, hostID, 4)
	server := listening(t, e)

	held := calling(t, e, "/hold")
	testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
	conn := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\nContent-Length: 5\r\n\r\nhello")
	testkit.Eventually(t, "the edge publishes the request with a short body as waiting", func() bool { return waitingAtEdges(t, pool) == 1 })
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the request whose client left is out of the line while the container is still full", func() bool {
		return waitingAtEdges(t, pool) == 0
	})
	close(host.release)
	answered(t, held, http.StatusOK, "that held the slot")
	if bodies, _ := host.served(); !slices.Equal(bodies, []int{0}) {
		t.Fatalf("the container served requests with bodies of %v bytes; want only the one that held it, not the one whose client left", bodies)
	}
}

// A client that declares a short body and does not send it keeps nothing
// of the workload's: the request takes a slot only once its body is whole,
// whether or not the host's agent admits. Other requests are served by the
// container meanwhile, and the request is served when its body comes. The
// client here sends Expect, so that the edge's 100 Continue says when the
// edge is waiting for the body.
func TestADeclaredBodyThatIsNotSentTakesNoSlot(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		admits bool
	}{
		{"to an agent that admits", true},
		{"to an agent from before admission", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = row.admits
			host.connect(t, pool, e, hostID, 4)
			server := listening(t, e)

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

// The server writes no response head while it waits to read a body its
// client sent with Expect. A workload that answers before such a body came
// is therefore answered through by ending the body, and the client gets
// the answer. From then on the edge no longer sees the client leave, so
// the request's deadline ends an answer that does not end itself. Either
// way the container is free again.
func TestAnAnswerBeforeTheBodyOfARequestSentWithExpectReachesTheClient(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name, path string
		ends       bool
	}{
		{"an answer that ends", "/early", true},
		{"an answer that does not end", "/early-open", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			if !row.ends {
				dbtest.Exec(t, pool, `update releases set spec = spec || '{"timeout_seconds": 3}'::jsonb`)
			}
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = true
			host.connect(t, pool, e, hostID, 4)
			server := listening(t, e)

			stalled := start(t, server, fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n",
				row.path, sharedHost, 4*shortBodyBytes))
			stalled.toldToContinue(t, "sent with Expect")
			close(host.release)
			status, body := stalled.next(t, "sent with Expect, answered before its body came,")
			if status != http.StatusUnauthorized {
				t.Fatalf("the request answered %d; want the workload's 401", status)
			}
			_, err := io.Copy(io.Discard, body)
			var timeout net.Error
			switch {
			case row.ends && err != nil:
				t.Fatalf("the workload's answer broke off: %v; want it whole", err)
			case !row.ends && err == nil:
				t.Fatal("an answer the workload never ended reached the client as a whole one; want it broken off at the deadline")
			case errors.As(err, &timeout) && timeout.Timeout():
				t.Fatalf("an answer the workload never ended was still open after %s; want it broken off at the request's deadline", testkit.WaitLimit)
			}
			testkit.Eventually(t, "the host has the container back", func() bool { return host.inFlight() == 0 })
			answered(t, calling(t, e, "/"), http.StatusOK, "to the container after the early answer")
		})
	}
}

// A body the edge cannot read to its end will never be whole. The host
// keeps a worker for it until the request's stream ends, so the edge ends
// the stream then and the container is free at once, not at the deadline.
func TestABodyThatCannotBeReadGivesItsContainerBackAtOnce(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		admits bool
	}{
		{"to an agent that admits", true},
		{"to an agent from before admission", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = row.admits
			host.connect(t, pool, e, hostID, 4)
			server := listening(t, e)

			broken := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\nnot a chunk\r\n")
			if status, _ := broken.next(t, "whose body breaks its framing"); status < http.StatusBadRequest {
				t.Fatalf("the request whose body breaks its framing answered %d; want an error", status)
			}
			testkit.Eventually(t, "the host has the container back", func() bool { return host.inFlight() == 0 })
			answered(t, calling(t, e, "/"), http.StatusOK, "to the container after the body that could not be read")
		})
	}
}

// Expect is the edge's server's to answer, and only an agent asks a
// supervisor to say when a worker has a request: the host is sent neither
// header from a caller.
func TestACallersExpectAndAdmissionHeadersStayAtTheEdge(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
	sharedWorkload(t, pool, hostID, 1)
	e := servingEdge(t, pool)
	host := newBoundedHost()
	host.admits = true
	host.connect(t, pool, e, hostID, 4)
	server := listening(t, e)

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

// The server sees a client leave only once the request's body is read to
// its end, and a body without a length or a long one is not read before
// its request has a slot. Its connection is watched instead, with nothing
// read from it, so such a request leaves the line when its client closes
// or resets the connection, as one with a short body does. The client's
// end of the connection closing is all the edge sees of a client that
// closed, so the clients here close only that end: a kernel resets a
// connection its client closed whole and left unanswered for a minute.
func TestARequestWithAnUnreadBodyLeavesTheLineWhenItsClientLeaves(t *testing.T) {
	t.Parallel()
	part := strings.Repeat("b", 1<<10)
	for _, row := range []struct {
		name, body string
		reset      bool
	}{
		{"a body without a length, sent whole", "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n", false},
		{"a long body, sent in part", fmt.Sprintf("Content-Length: %d\r\n\r\n%s", 4*shortBodyBytes, part), false},
		{"a long body, sent in part by a client that resets", fmt.Sprintf("Content-Length: %d\r\n\r\n%s", 4*shortBodyBytes, part), true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = true
			host.connect(t, pool, e, hostID, 4)
			server := listening(t, e)

			held := calling(t, e, "/hold")
			testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
			client := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\n"+row.body)
			testkit.Eventually(t, "the edge publishes the request with an unread body as waiting", func() bool { return waitingAtEdges(t, pool) == 1 })
			if row.reset {
				client.leave(t)
			} else {
				client.endSending(t)
			}
			testkit.Eventually(t, "the request whose client left is out of the line while the container is still full", func() bool {
				return waitingAtEdges(t, pool) == 0
			})
			close(host.release)
			answered(t, held, http.StatusOK, "that held the slot")
			if bodies, broke := host.served(); broke != "" || !slices.Equal(bodies, []int{0}) {
				t.Fatalf("the container served requests with bodies of %v bytes and the edge broke the protocol by %q; want only the request that held it, not the one whose client left",
					bodies, broke)
			}
		})
	}
}

// A pod's or sandbox's port answers through the edge as a workload does: an
// answer that comes while the request's body is still awaited reaches the
// client, with or without Expect, and the port's container has the request
// no longer.
func TestAPortsAnswerBeforeTheBodyOfItsRequestReachesTheClient(t *testing.T) {
	t.Parallel()
	for _, row := range []struct{ name, expect string }{
		{"a body sent as it is", ""},
		{"a body sent with Expect", "Expect: 100-continue\r\n"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			host, e, server, address := portHost(t)
			// Too long to be read before the request is sent on, and short
			// enough that a server that reads what is left of a body before
			// it answers would wait for it.
			stalled := start(t, server, fmt.Sprintf("POST /early HTTP/1.1\r\nHost: %s\r\n%sContent-Length: %d\r\n\r\n", address, row.expect, 2*shortBodyBytes))
			if row.expect != "" {
				stalled.toldToContinue(t, "to a port, sent with Expect")
			}
			close(host.release)
			status, body := stalled.next(t, "to a port, answered before its body came,")
			if status != http.StatusUnauthorized {
				t.Fatalf("the request answered %d; want the port's 401", status)
			}
			if _, err := io.Copy(io.Discard, body); err != nil {
				t.Fatalf("the port's answer broke off: %v; want it whole", err)
			}
			testkit.Eventually(t, "the host has the container back", func() bool { return host.inFlight() == 0 })
			w := httptest.NewRecorder()
			e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("the port answered %d after the early answer; want 200", w.Code)
			}
		})
	}
}

// An answer that ended the body of a request sent with Expect leaves the
// server blind to the client, and a port's request has no deadline. The
// edge watches the connection from then on, so an answer that never ends
// is over when its client leaves.
func TestAnAnswerThatEndedItsRequestsBodyIsOverWhenTheClientLeaves(t *testing.T) {
	t.Parallel()
	host, _, server, address := portHost(t)
	stalled := start(t, server, fmt.Sprintf("POST /early-open HTTP/1.1\r\nHost: %s\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", address, 4*shortBodyBytes))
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

// A body the edge cannot read to its end is its caller's fault: one that
// breaks its framing, one that ends before its declared length, and one
// whose connection is reset answer 400, not the 502 of a fault on the
// platform's side. A caller that ended its body early still reads that
// answer; one that reset its connection has it in the request's record.
func TestABodyItsCallerBreaksIsAnswered400(t *testing.T) {
	t.Parallel()
	long := fmt.Sprintf("Expect: 100-continue\r\nContent-Length: %d\r\n\r\n", 4*shortBodyBytes)
	for _, row := range []struct {
		name, head, sent string
		// continued means the edge reads the body before the rest is sent.
		continued, reset bool
	}{
		{name: "a streamed body that breaks its framing", head: "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\nnot a chunk\r\n"},
		{name: "a short body that ends before its declared length", head: "Content-Length: 5\r\n\r\nhel"},
		{name: "a streamed body that ends before its declared length", head: long, sent: "hel", continued: true},
		{name: "a streamed body whose connection is reset", head: long, sent: "hel", continued: true, reset: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = true
			host.connect(t, pool, e, hostID, 4)
			server := listening(t, e)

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
				status, body := broken.next(t, "with "+row.name)
				said, _ := io.ReadAll(body)
				if status != http.StatusBadRequest || !strings.Contains(string(said), "the request body could not be read") {
					t.Fatalf("a request with %s answered %d %s; want 400 and that the request body could not be read", row.name, status, said)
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

// A request that ends because its client left is one the edge writes no
// answer of a workload's for. The server would write an empty 200, which a
// client that closed only its end of the connection reads as success for a
// request that never ran, so the edge answers 499, the status such a
// request is recorded with.
func TestARequestThatEndsWithItsClientGoneIsNotAnsweredSuccess(t *testing.T) {
	t.Parallel()
	for _, row := range []struct{ name, rest string }{
		{"a request with no body", "\r\n"},
		{"a request with a long body, sent in part", fmt.Sprintf("Content-Length: %d\r\n\r\npart", 4*shortBodyBytes)},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = true
			host.connect(t, pool, e, hostID, 4)
			server := listening(t, e)

			held := calling(t, e, "/hold")
			testkit.Eventually(t, "the held request takes the container's one slot", func() bool { return host.inFlight() == 1 })
			client := start(t, server, "POST / HTTP/1.1\r\nHost: "+sharedHost+"\r\n"+row.rest)
			testkit.Eventually(t, "the edge publishes the request as waiting", func() bool { return waitingAtEdges(t, pool) == 1 })
			client.endSending(t)
			if status, _ := client.next(t, "that left the line with its client gone"); status != statusClientClosed {
				t.Fatalf("%s that left the line with its client gone was answered %d; want %d", row.name, status, statusClientClosed)
			}
			recorded := testkit.Await(t, "the request is recorded", func() (bookedConnection, bool) {
				b := booked(t, pool)
				return b, b.Records == 1
			})
			if recorded.Status != statusClientClosed {
				t.Fatalf("%s whose client left is recorded with status %d; want %d", row.name, recorded.Status, statusClientClosed)
			}
			close(host.release)
			answered(t, held, http.StatusOK, "that held the slot")
		})
	}
}

// Ending an exchange ends the reading of a body still being sent, which the
// server takes for the client leaving. A host whose stream fails, or a
// container that fails the request, while a client is still sending is the
// platform's fault all the same: the client, which is there, is answered
// 502, and a workload's request is recorded with it.
func TestARequestThatFailsPastTheEdgeWhileItsBodyIsStillSentAnswers502(t *testing.T) {
	t.Parallel()
	t.Run("a workload whose host's stream fails", func(t *testing.T) {
		t.Parallel()
		pool := dbtest.New(t)
		hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
		sharedWorkload(t, pool, hostID, 1)
		e := servingEdge(t, pool)
		host := newBoundedHost()
		host.admits = true
		host.connect(t, pool, e, hostID, 4)
		stillSendingAnswers502(t, host, listening(t, e), "/lost", sharedHost)
		recorded := testkit.Await(t, "the request is recorded", func() (bookedConnection, bool) {
			b := booked(t, pool)
			return b, b.Records == 1
		})
		if recorded.Status != http.StatusBadGateway {
			t.Fatalf("a request whose host failed while its body was still being sent is recorded with status %d; want 502", recorded.Status)
		}
	})
	t.Run("a port whose container fails the request", func(t *testing.T) {
		t.Parallel()
		host, _, server, address := portHost(t)
		stillSendingAnswers502(t, host, server, "/failed", address)
	})
}

// stillSendingAnswers502 sends the start of a request for path at address
// whose body the edge reads, lets the host fail it, and wants 502.
func stillSendingAnswers502(t *testing.T, host *boundedHost, server *httptest.Server, path, address string) {
	t.Helper()
	sending := start(t, server, fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", path, address, 4*shortBodyBytes))
	sending.toldToContinue(t, "whose body is still being sent")
	close(host.release)
	if status, _ := sending.next(t, "that failed past the edge while its body was still being sent"); status != http.StatusBadGateway {
		t.Fatalf("a request that failed past the edge while its body was still being sent answered %d; want 502", status)
	}
}

// An answer that breaks off after its status was sent ends its connection,
// which is the only way to say so. That holds whatever broke it off: the
// host's stream failing while the request's body is still being sent, or a
// client that closed its end of the connection and still reads.
func TestAnAnswerThatBreaksOffNeverEndsAsAWholeOne(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name, request string
		// closes means the client closes its end once the answer began.
		closes bool
	}{
		{"the host's stream failing while the body is still being sent",
			fmt.Sprintf("POST /early-lost HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\npart", sharedHost, 4*shortBodyBytes), false},
		{"its client closing its end of the connection", "GET /early-open HTTP/1.1\r\nHost: " + sharedHost + "\r\n\r\n", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			hostID := dbtest.NewHost(t, pool, 4000, 1<<32)
			sharedWorkload(t, pool, hostID, 1)
			e := servingEdge(t, pool)
			host := newBoundedHost()
			host.admits = true
			host.connect(t, pool, e, hostID, 4)
			server := listening(t, e)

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
