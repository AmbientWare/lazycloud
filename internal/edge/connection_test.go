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
	server := httptest.NewServer(e)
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
