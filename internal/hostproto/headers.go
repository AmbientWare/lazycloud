package hostproto

import (
	"io"
	"net/http"
	"strings"
)

// TaskHeader names the task whose attempt makes a container API call.
const TaskHeader = "LazyCloud-Task"

// AdmitHeader on a request to a container's supervisor asks for 100 Continue
// once a worker has the request, after which the supervisor does not answer
// it busy. Only the traffic program sets it, for a request whose body the edge holds
// until then: the edge removes a caller's own, and the supervisor removes it
// before the workload sees the request.
const AdmitHeader = "Lazycloud-Admit"

// ListenMetadata names, on a Forward call, the Listen it belongs to.
const ListenMetadata = "lazycloud-listen"

// HeadersOut lists h as wire headers, one per value.
func HeadersOut(h http.Header) []*Header {
	out := make([]*Header, 0, len(h))
	for name, values := range h {
		for _, value := range values {
			out = append(out, &Header{Name: name, Value: value})
		}
	}
	return out
}

// HeadersIn adds wire headers to h.
func HeadersIn(h http.Header, headers []*Header) {
	for _, header := range headers {
		h.Add(header.GetName(), header.GetValue())
	}
}

// hopHeaders describe one connection, and Proxy-Authorization is a
// credential no workload may see. Expect is answered by the server that
// received it: one passed on makes the next server hold its answer back
// while it waits for a body that does not come.
var hopHeaders = []string{ //nolint:gochecknoglobals // a constant list
	"Connection", "Expect", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// DropHopHeaders removes from h the headers no forwarded exchange passes on.
func DropHopHeaders(h http.Header) {
	for _, name := range hopHeaders {
		h.Del(name)
	}
}

// IsHopHeader reports whether DropHopHeaders removes name.
func IsHopHeader(name string) bool {
	for _, hop := range hopHeaders {
		if strings.EqualFold(hop, name) {
			return true
		}
	}
	return false
}

// WithoutBody gives r an empty body that net/http's Transport sends at most
// once. It sends a request with no body again when the reused connection it
// went out on closes unanswered, if its method is safe or it names an
// idempotency key, and by then the workload may have run it. A body the
// Transport cannot rewind stops that; other requests keep a length of zero.
func WithoutBody(r *http.Request) {
	r.Body, r.ContentLength = http.NoBody, 0
	if !resentByTransport(r) {
		return
	}
	r.Body = io.NopCloser(http.NoBody)
	// Without this, a method that usually has a body is sent chunked.
	r.TransferEncoding = []string{"identity"}
}

func resentByTransport(r *http.Request) bool {
	switch r.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	_, key := r.Header["Idempotency-Key"]
	_, xKey := r.Header["X-Idempotency-Key"]
	return key || xKey
}
