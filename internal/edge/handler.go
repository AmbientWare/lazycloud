package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/limitio"
	"github.com/AmbientWare/lazycloud/internal/telemetry"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const (
	// shortBodyBytes is the longest body of a declared length the edge
	// reads before the request waits for a slot or takes one. Such a body
	// is whole before a worker is kept for it, the server sees its client
	// leave while the request waits, and it can be sent again to a host
	// that refuses the request after it was sent.
	shortBodyBytes = 64 << 10
	// maxNotRunningTries bounds how often one request is sent again after a
	// host said the container does not run there. Unlike a busy container,
	// that is PostgreSQL and the host disagreeing, which waiting in line
	// does not settle.
	maxNotRunningTries = 16
)

// ServeHTTP serves workload traffic: it resolves the host, authenticates,
// admits the request and forwards it to a container, or runs a function.
func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if label, under := e.urls.hostLabel(r.Host); under {
		if id, port, ok := portLabel(label); ok {
			e.servePod(w, r, id, port)
			return
		}
	}
	t, err := e.resolve(ctx, r.Host)
	if err != nil {
		e.fail(w, r, err)
		return
	}
	if t.authorized && e.turnedAway(w, r, t.workload) {
		return
	}
	e.serveTarget(w, r, t, t.authorized)
}

func (e *Edge) serveTarget(out http.ResponseWriter, r *http.Request, t target, platformTokenConsumed bool) {
	flow := e.OpenFlow(t.workload.workspace, t.workload.appID, t.workload.id)
	defer flow.Close()
	w := flow.meter(out)
	if refusal := t.workload.refusal; refusal != nil {
		apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, refusal.Error())
		return
	}
	switch t.workload.kind {
	case apitypes.WorkloadKindFunction:
		e.invoke(w, r, t)
	case apitypes.WorkloadKindEndpoint:
		if r.URL.Path != t.release.route {
			apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, "endpoint route not found")
			return
		}
		if !t.release.allows(r.Method) {
			w.Header().Set("Allow", strings.Join(t.release.methods, ", "))
			apitypes.WriteError(w, http.StatusMethodNotAllowed, apitypes.InvalidRequest, "endpoint method not allowed")
			return
		}
		fallthrough
	case apitypes.WorkloadKindAsgi:
		e.serveRecorded(w, r, t, func(w http.ResponseWriter, r *http.Request, rec *requestRecord) {
			e.proxy(w, r, t, platformTokenConsumed, rec)
		})
	case apitypes.WorkloadKindPod, apitypes.WorkloadKindSandbox:
		apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, "pods answer on <id>-<port> hosts")
	default:
		apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, "no workload answers on this host")
	}
}

func (e *Edge) fail(w http.ResponseWriter, r *http.Request, err error) {
	var failed *releaseFailedError
	var refused *apitypes.Error
	var unread *bodyError
	switch {
	case errors.As(context.Cause(r.Context()), &refused):
		// The request was ended because the access that admitted it ended:
		// it is answered as a new request would be.
		apitypes.WriteJSON(w, refused.Code.HTTPStatus(), refused)
	case errors.As(err, &unread):
		// Before the client's leaving is looked at: a client that ended its
		// body early may still read the answer.
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, unread.Error())
	case errors.As(err, &refused) && (refused.Code == apitypes.Unsupported || refused.Code == apitypes.PaymentRequired ||
		refused.Code == apitypes.LimitReached):
		apitypes.WriteJSON(w, refused.Code.HTTPStatus(), refused)
	case errors.Is(err, errNoRoute):
		apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, err.Error())
	case errors.Is(err, identity.ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", "Bearer")
		apitypes.WriteError(w, http.StatusUnauthorized, apitypes.Unauthenticated, "a valid bearer token is required")
	case errors.Is(err, identity.ErrForbidden), errors.Is(err, identity.ErrNotFound):
		apitypes.WriteError(w, http.StatusForbidden, apitypes.Forbidden, "the token cannot reach this workspace")
	case errors.Is(err, errCrossOrigin):
		apitypes.WriteError(w, http.StatusForbidden, apitypes.Forbidden, err.Error())
	case errors.Is(err, errTooManyWait):
		apitypes.WriteError(w, http.StatusTooManyRequests, apitypes.Unavailable, "endpoint request buffer is full")
	case errors.Is(err, errNoCapacity):
		apitypes.WriteError(w, http.StatusGatewayTimeout, apitypes.Unavailable, err.Error())
	case errors.As(err, &failed):
		apitypes.WriteError(w, http.StatusInternalServerError, apitypes.Internal, failed.Error())
	case errors.Is(err, errBodyTooLarge):
		apitypes.WriteError(w, http.StatusRequestEntityTooLarge, apitypes.PayloadTooLarge, err.Error())
	case errors.Is(err, errBusy), errors.Is(err, errNoStream), errors.Is(err, errBufferFull):
		apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Unavailable, err.Error())
	case r.Context().Err() != nil && !errors.Is(err, ErrHostFailed):
		// The server would answer an empty 200, which a client that closed
		// only its end of the connection reads as success.
		apitypes.WriteError(w, statusClientClosed, apitypes.Unavailable, "the request ended before it was answered")
	default:
		e.logger.ErrorContext(r.Context(), "edge request failed", "host", r.Host, "path", r.URL.Path, "error", err)
		apitypes.WriteError(w, http.StatusBadGateway, apitypes.Unavailable, "the request could not reach the workload")
	}
}

var (
	errBodyTooLarge = fmt.Errorf("the request body exceeds %d bytes", execution.MaxPayloadBytes)
	errBusy         = errors.New("every container is busy")
	errBufferFull   = errors.New("the edge holds too many request bodies; try again")
)

// bodyError is a request body the edge could not read to its end: its
// framing is broken, it ended before its declared length, or its
// connection failed. Each is the caller's fault.
type bodyError struct{ err error }

func (b *bodyError) Error() string {
	if _, network := errors.AsType[net.Error](b.err); network {
		return "the request body could not be read: its connection failed"
	}
	return "the request body could not be read: " + b.err.Error()
}

func (b *bodyError) Unwrap() error { return b.err }

// ErrHostFailed is the failure of an exchange whose client was still there.
// Ending an exchange ends the reading of a body that is still being sent,
// which the server takes for the client leaving, so the request's context
// no longer tells that client from one that left.
var ErrHostFailed = errors.New("the host failed the request")

// hostFailed is err as the failure of an exchange whose client had left or
// was still there.
func hostFailed(left bool, err error) error {
	if left {
		return err
	}
	return fmt.Errorf("%w: %w", ErrHostFailed, err)
}

// readWhole reads a request body of at most limit bytes.
func readWhole(r io.Reader, limit int64) ([]byte, error) {
	data, err := limitio.ReadAtMost(r, limit)
	switch {
	case errors.Is(err, limitio.ErrTooLarge):
		return nil, errBodyTooLarge
	case errors.Is(err, errBufferFull):
		return nil, errBufferFull
	case err != nil:
		return nil, &bodyError{err}
	}
	return data, nil
}

func isPlatformToken(value string) bool {
	_, credential, found := strings.Cut(strings.TrimSpace(value), " ")
	if !found {
		credential = value
	}
	return strings.HasPrefix(strings.TrimSpace(credential), identity.TokenPrefix)
}

// requestBody is a request's body on its way to a container. An endpoint's
// is read whole first, since a failed attempt sends it again, and so is a
// short one of a declared length; any other is read from the client as it
// is sent.
type requestBody struct {
	buffered []byte
	stream   io.Reader
	// client is stream when it reads the client's connection.
	client *clientBody
	// started means a host was sent the start of stream, which the client
	// will not send again.
	started bool
	upgrade bool
	release func()
}

// clientBody is a request body read from the client's connection as it is
// sent, whose reading can be ended while a read waits for a client that
// sends nothing.
type clientBody struct {
	r  io.Reader
	rc *http.ResponseController
	// conn is the client's connection where it can be watched, and unread
	// the watch on it until the body is first read.
	conn   net.Conn
	unread *connWatch
	// reading is held for the length of a read.
	reading sync.Mutex
	ended   atomic.Bool
	// failed is the error of a read that end did not cause, the body's end
	// aside. The body's sender writes it; it is read once the sender is done.
	failed error
}

var errBodyEnded = errors.New("the reading of the request body was ended")

func (b *clientBody) Read(p []byte) (int, error) {
	b.reading.Lock()
	defer b.reading.Unlock()
	if b.ended.Load() {
		return 0, errBodyEnded
	}
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && !b.ended.Load() {
		b.failed = err
	}
	return n, err
}

// end stops the reading for good: a read in flight returns and none starts.
// Only a read deadline in the past ends a read of the connection, and the
// server takes that failed read for the client leaving: it cancels the
// request's context and stops watching the connection.
func (b *clientBody) end() {
	b.ended.Store(true)
	_ = b.rc.SetReadDeadline(time.Now())
	b.reading.Lock()
	defer b.reading.Unlock()
}

// unwatch ends the watch that stands in for a read of the body. The
// request's own goroutine calls it before the body is read, the connection
// is taken over, or the request returns.
func (b *clientBody) unwatch() {
	b.unread.stop(time.Time{})
	b.unread = nil
}

// resendable reports whether the whole body can still be sent to a
// container.
func (b *requestBody) resendable() bool { return b.stream == nil || !b.started }

func (b *requestBody) empty() bool { return b.stream == nil && len(b.buffered) == 0 }

const maxBufferedBodyBytes = 512 << 20

type bodyBudget struct{ used atomic.Int64 }

func (b *bodyBudget) reserve(n int64) bool {
	if b.used.Add(n) > maxBufferedBodyBytes {
		b.used.Add(-n)
		return false
	}
	return true
}

type budgetReader struct {
	r        io.Reader
	budget   *bodyBudget
	reserved int64
}

func (br *budgetReader) Read(p []byte) (int, error) {
	n, err := br.r.Read(p)
	if n > 0 {
		if !br.budget.reserve(int64(n)) {
			return 0, errBufferFull
		}
		br.reserved += int64(n)
	}
	return n, err
}

// readBody returns r's body on its way to a container. The server sees a
// client leave only once the body is read to its end, so until a body left
// unread here is read its connection is watched instead, and left is
// called if the client leaves meanwhile.
func (e *Edge) readBody(r *http.Request, rc *http.ResponseController, endpoint bool, left func()) (*requestBody, error) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return &requestBody{release: func() {}}, nil
	}
	body := &requestBody{stream: r.Body, release: func() {}}
	var err error
	switch {
	case endpoint:
		err = e.keep(body, execution.MaxPayloadBytes)
	case r.ContentLength > 0 && r.ContentLength <= shortBodyBytes:
		err = e.keep(body, shortBodyBytes)
	default:
		// The body is still being sent while the response comes back.
		_ = rc.EnableFullDuplex()
		client := &clientBody{r: r.Body, rc: rc, conn: connOf(r)}
		client.unread = watchConn(client.conn, left)
		body.client, body.stream = client, client
		body.release = client.unwatch
	}
	if err != nil {
		body.release()
		return nil, err
	}
	return body, nil
}

// keep reads body's stream into memory, at most limit bytes, so that it can
// be sent more than once.
func (e *Edge) keep(body *requestBody, limit int64) error {
	reader := &budgetReader{r: body.stream, budget: &e.bodies}
	body.release = func() { e.bodies.used.Add(-reader.reserved) }
	data, err := readWhole(reader, limit)
	if err != nil {
		return err
	}
	body.buffered, body.stream = data, nil
	return nil
}

func (e *Edge) proxy(w http.ResponseWriter, r *http.Request, t target, platformTokenConsumed bool, rec *requestRecord) {
	if e.lineFull(t.release) {
		e.fail(w, r, errTooManyWait)
		return
	}
	ctx, left := context.WithCancel(r.Context())
	defer left()
	r = r.WithContext(ctx)
	rc := http.NewResponseController(w)
	body, err := e.readBody(r, rc, t.workload.kind == apitypes.WorkloadKindEndpoint, left)
	if err != nil {
		e.fail(w, r, err)
		return
	}
	defer body.release()
	body.upgrade = r.Header.Get("Upgrade") != ""
	head := e.requestHead(r, platformTokenConsumed, body, rec.id.String())
	deadline := time.Now().Add(t.release.timeout)
	attempts := 1
	if t.workload.kind == apitypes.WorkloadKindEndpoint {
		attempts = t.release.attempts
	}
	policy := execution.RetryPolicyOf(t.release.spec)
	var held, refused *lease
	defer func() {
		if held != nil {
			held.end()
		}
	}()
	for attempt, tries, notRunning := 1, 0, 0; ; tries++ {
		next, err := e.tracedAcquire(ctx, t, deadline, refused)
		if err != nil {
			e.fail(w, r, err)
			return
		}
		held, refused = next, nil
		rec.container = held.slot.id
		forwardCtx, forward := telemetry.Start(ctx, "edge.forward", trace.WithAttributes(
			telemetry.Container(held.slot.id.String()), attribute.Int("lazycloud.try", tries+1)))
		ex, err := e.exchange(forwardCtx, held.slot.host, &hostproto.RequestHead{
			ContainerId: held.slot.id.String(), Kind: &hostproto.RequestHead_Http{Http: head},
		}, rc, body, deadline)
		if err == nil {
			forward.SetAttributes(attribute.Int("http.response.status_code", int(ex.first.GetHead().GetStatus())))
			if refusal := ex.first.GetError(); refusal != nil {
				forward.SetAttributes(attribute.String("lazycloud.refusal", refusal.GetKind().String()))
			}
		}
		telemetry.Fail(forward, err)
		if err != nil {
			e.fail(w, r, err)
			return
		}
		if refusal := ex.first.GetError(); refusal != nil {
			ex.close()
			busy := refusal.GetKind() == hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY
			gone := refusal.GetKind() == hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING
			if !busy && !gone {
				e.logger.WarnContext(ctx, "forward failed", "container_id", held.slot.id, "message", refusal.GetMessage())
				apitypes.WriteError(w, http.StatusBadGateway, apitypes.Unavailable, "the workload's container failed: "+refusal.GetMessage())
				return
			}
			if gone {
				notRunning++
				e.markChanged(t.workload.id)
			}
			if body.resendable() && notRunning <= maxNotRunningTries {
				refused = held
				continue
			}
			held.turnedAway()
			e.fail(w, r, errBusy)
			return
		}
		status := int(ex.first.GetHead().GetStatus())
		if (status < 200 || status >= 400) && status != http.StatusSwitchingProtocols && attempt < attempts && body.resendable() {
			held.end()
			ex.close()
			attempt++
			if !sleepUntil(ctx, policy.NextAttemptDelay(attempt), deadline) {
				e.fail(w, r, errNoCapacity)
				return
			}
			continue
		}
		e.respond(w, r, ex)
		return
	}
}

func (e *Edge) tracedAcquire(ctx context.Context, t target, deadline time.Time, refused *lease) (*lease, error) {
	ctx, span := telemetry.Start(ctx, "edge.acquire", trace.WithAttributes(attribute.String(telemetry.AttrRelease, t.release.id.String())))
	l, err := e.acquire(ctx, t, deadline, refused)
	if err == nil {
		span.SetAttributes(telemetry.Container(l.slot.id.String()), attribute.Bool("lazycloud.cold", l.cold))
		if l.cold {
			span.AddLink(trace.Link{SpanContext: telemetry.SpanContextOf(l.slot.traceparent)})
		}
	}
	telemetry.Fail(span, err)
	return l, err
}

// requestHead is r as a container is sent it. request is the id it is
// recorded under; a request that is not recorded carries none.
func (e *Edge) requestHead(r *http.Request, platformTokenConsumed bool, body *requestBody, request string) *hostproto.HttpRequest {
	header := r.Header.Clone()
	header.Del(RequestIDHeader)
	if request != "" {
		header.Set(RequestIDHeader, request)
	}
	hostproto.DropHopHeaders(header)
	header.Del(hostproto.AdmitHeader)
	DropCookies(header, isGateCookie)
	if body.upgrade {
		header.Set("Connection", "Upgrade")
		header.Set("Upgrade", r.Header.Get("Upgrade"))
	}
	if platformTokenConsumed {
		header.Del("Authorization")
	} else {
		var own []string
		for _, value := range header.Values("Authorization") {
			if !isPlatformToken(value) {
				own = append(own, value)
			}
		}
		header.Del("Authorization")
		for _, value := range own {
			header.Add("Authorization", value)
		}
	}
	if client, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if prior := header.Get("X-Forwarded-For"); prior != "" {
			client = prior + ", " + client
		}
		header.Set("X-Forwarded-For", client)
	}
	header.Set("X-Forwarded-Host", r.Host)
	header.Set("X-Forwarded-Proto", e.urls.scheme)
	header.Del("Content-Length")
	if len(body.buffered) > 0 {
		header.Set("Content-Length", fmt.Sprint(len(body.buffered)))
	} else if body.stream != nil && r.ContentLength > 0 {
		header.Set("Content-Length", fmt.Sprint(r.ContentLength))
	}
	return &hostproto.HttpRequest{Method: r.Method, Uri: r.URL.RequestURI(), Host: r.Host, Headers: hostproto.HeadersOut(header)}
}

type exchangeState struct {
	stream *parkedStream
	body   *requestBody
	rc     *http.ResponseController
	first  *hostproto.ForwardUp
	// sending is closed once the body's sender is done; a body that was
	// never sent has none.
	sending chan struct{}
	started bool
	stop    func() bool
	// stayed means the client was still there when the exchange was closed.
	stayed   bool
	deadline time.Time
	// unbound stops what ends, at the deadline, a response whose client's
	// leaving the server no longer sees, and left is the watch that sees it
	// instead.
	unbound func() bool
	left    *connWatch
}

// at runs f at deadline and returns what stops that. The zero deadline
// never comes.
func at(deadline time.Time, f func()) (stop func() bool) {
	if deadline.IsZero() {
		return func() bool { return false }
	}
	return time.AfterFunc(time.Until(deadline), f).Stop
}

// exchange sends the request head to its container on host and returns the
// first answer: a response head or a refusal. deadline bounds the wait for
// it, and is zero for a request that has none. The body of a request
// to a workload is held until the host says the container took the request,
// so a refused request is still whole. An agent from before admission
// cannot say: it is sent the body with the head and may refuse afterwards.
func (e *Edge) exchange(ctx context.Context, host uuid.UUID, head *hostproto.RequestHead, rc *http.ResponseController, body *requestBody, deadline time.Time) (*exchangeState, error) {
	p, err := e.stream(ctx, host)
	if err != nil {
		return nil, err
	}
	ex := &exchangeState{stream: p, body: body, rc: rc, sending: make(chan struct{}), deadline: deadline}
	ex.stop = context.AfterFunc(ctx, func() { p.finish(status.Error(codes.Canceled, "the client left")) })
	held := p.admits && head.GetHttp() != nil && !body.upgrade && !body.empty()
	head.Held = held
	if err := p.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Head{Head: head}}); err != nil {
		ex.close()
		return nil, fmt.Errorf("send request head: %w", err)
	}
	send := func() {
		if body.client != nil && !body.upgrade {
			body.client.unwatch()
		}
		ex.started, body.started = true, true
		go func() { // ex.close waits on sending
			defer close(ex.sending)
			// A host keeps a worker for a body that will never be whole
			// until its stream ends.
			if sendRequestBody(p, body) != nil && body.client != nil && body.client.failed != nil {
				p.finish(status.Error(codes.Canceled, "the request body could not be read"))
			}
		}()
	}
	if !held {
		send()
	}
	late := at(deadline, func() { p.finish(status.Error(codes.DeadlineExceeded, "no response before the timeout")) })
	first, err := p.stream.Recv()
	if err == nil && held && first.GetAdmitted() != nil {
		send()
		first, err = p.stream.Recv()
	}
	late()
	if !ex.started {
		close(ex.sending)
	}
	if err == nil && first.GetHead() == nil && first.GetError() == nil {
		err = errors.New("the agent answered without a response head")
	}
	if err != nil {
		left := ex.close()
		if body.client != nil && body.client.failed != nil {
			return nil, &bodyError{body.client.failed}
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return nil, errNoCapacity
		}
		if p.relayed && status.Code(err) == codes.Unavailable {
			e.forgetPeer(host)
			ex.first = hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, err.Error())
			return ex, nil
		}
		return nil, hostFailed(left, fmt.Errorf("receive response head: %w", err))
	}
	ex.first = first
	return ex, nil
}

// reading reports whether the body's sender may still read the client's
// connection.
func (ex *exchangeState) reading() bool {
	if !ex.started || ex.body.client == nil || ex.body.upgrade {
		return false
	}
	select {
	case <-ex.sending:
		return false
	default:
		return true
	}
}

// close ends the exchange and reports whether its client had left by then.
// That is looked at first: ending the reading of a body makes the server
// cancel the request's context as it does when a client leaves.
func (ex *exchangeState) close() (left bool) {
	ex.stayed = ex.stop() || ex.stayed
	if ex.unbound != nil {
		ex.unbound()
	}
	// The server's own read of what is left of the body, once the request
	// returns, fails at once under this deadline.
	ex.left.stop(longAgo)
	ex.left = nil
	ex.stream.finish(nil)
	if ex.reading() {
		ex.body.client.end()
	}
	if ex.started {
		<-ex.sending
	}
	return !ex.stayed
}

func sendRequestBody(p *parkedStream, body *requestBody) error {
	if body.upgrade {
		return nil
	}
	if body.stream == nil {
		if _, err := p.sendData(body.buffered); err != nil {
			return err
		}
	} else if err := hostproto.SendChunks(body.stream, hostproto.ForwardChunk, func(chunk []byte) error {
		_, err := p.sendData(chunk)
		return err
	}); err != nil {
		return err
	}
	if err := p.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}}); err != nil {
		return fmt.Errorf("send end: %w", err)
	}
	return nil
}

func (e *Edge) respond(w http.ResponseWriter, r *http.Request, ex *exchangeState) {
	head := ex.first.GetHead()
	if head.GetStatus() == http.StatusSwitchingProtocols {
		e.tunnel(w, ex)
		return
	}
	header := w.Header()
	ours := header.Get(RequestIDHeader)
	hostproto.HeadersIn(header, head.GetHeaders())
	if ours != "" {
		header.Set(RequestIDHeader, ours)
	}
	hostproto.DropHopHeaders(header)
	// The server writes no response head while a read of a body sent with
	// Expect waits for the client, so an answer that comes before the end
	// of such a body ends the body; the server closes the connection after
	// that answer for the same reason. The server takes the ended read for
	// the client leaving and sees nothing of the client from then on, so
	// the connection is watched for the rest of the answer, which the
	// request's deadline bounds as well.
	cut := r.Header.Get("Expect") != "" && ex.reading()
	if cut {
		ex.stayed = ex.stop()
		ex.unbound = at(ex.deadline, func() {
			ex.stream.finish(status.Error(codes.DeadlineExceeded, "the response did not end before the timeout"))
		})
		ex.body.client.end()
		ex.left = watchConn(ex.body.client.conn, func() { ex.stream.finish(status.Error(codes.Canceled, "the client left")) })
	}
	w.WriteHeader(int(head.GetStatus()))
	rc := ex.rc
	_ = rc.Flush()
	complete := false
	for {
		msg, err := ex.stream.stream.Recv()
		if err != nil {
			break
		}
		if data := msg.GetData(); data != nil {
			if _, err := w.Write(data); err != nil {
				break
			}
			_ = rc.Flush()
			continue
		}
		complete = msg.GetEnd() != nil
		break
	}
	ex.close()
	if !complete {
		// The response broke off after its status was sent; dropping the
		// connection is the only way to tell the client it is incomplete,
		// and one that closed only its end of the connection still reads.
		panic(http.ErrAbortHandler)
	}
}

func (e *Edge) tunnel(w http.ResponseWriter, ex *exchangeState) {
	defer ex.close()
	header := http.Header{}
	hostproto.HeadersIn(header, ex.first.GetHead().GetHeaders())
	if ours := w.Header().Get(RequestIDHeader); ours != "" {
		header.Set(RequestIDHeader, ours)
	}
	<-ex.sending
	if ex.body.client != nil {
		ex.body.client.unwatch()
	}
	switchProtocols(w, header, &streamTunnel{stream: ex.stream})
}

type streamTunnel struct {
	stream *parkedStream
	unread []byte
}

func (t *streamTunnel) Read(p []byte) (int, error) {
	for len(t.unread) == 0 {
		msg, err := t.stream.stream.Recv()
		if err != nil {
			return 0, fmt.Errorf("receive tunnel bytes: %w", err)
		}
		if msg.GetData() == nil {
			return 0, io.EOF
		}
		t.unread = msg.GetData()
	}
	n := copy(p, t.unread)
	t.unread = t.unread[n:]
	return n, nil
}

func (t *streamTunnel) Write(p []byte) (int, error) {
	return t.stream.sendData(p)
}

func (t *streamTunnel) CloseWrite() error {
	if err := t.stream.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}}); err != nil {
		return fmt.Errorf("end tunnel: %w", err)
	}
	return nil
}

func (t *streamTunnel) Close() error {
	t.stream.finish(nil)
	return nil
}

func sleepUntil(ctx context.Context, d time.Duration, deadline time.Time) bool {
	if time.Now().Add(d).After(deadline) {
		return false
	}
	return hostproto.Sleep(ctx, d)
}
