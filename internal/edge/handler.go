package edge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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
	shortBodyBytes     = 64 << 10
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
	if t.authorized {
		held, hold := e.admit(w, r, t.workload)
		if held == nil {
			return
		}
		defer hold.Release()
		r = held
	}
	e.serveTarget(w, r, t, t.authorized)
}

func (e *Edge) serveTarget(out http.ResponseWriter, r *http.Request, t target, platformTokenConsumed bool) {
	flow := e.OpenFlow(t.workload.workspace, t.workload.appID, t.workload.id)
	defer flow.Close()
	w := flow.Writer(out)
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
	case apitypes.WorkloadKindWeb:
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
	if ended, ok := apitypes.EndedFor(r.Context()); ok {
		apitypes.WriteJSON(w, ended.Code.HTTPStatus(), ended)
		return
	}
	switch {
	case errors.As(err, &unread):
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, unread.Error())
	case errors.As(err, &refused) && (refused.Code == apitypes.Unsupported || refused.Code == apitypes.PaymentRequired ||
		refused.Code == apitypes.LimitReached || refused.Code == apitypes.Unavailable):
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
	case errors.As(err, &failed):
		apitypes.WriteError(w, http.StatusInternalServerError, apitypes.Internal, failed.Error())
	case errors.Is(err, errBodyTooLarge):
		apitypes.WriteError(w, http.StatusRequestEntityTooLarge, apitypes.PayloadTooLarge, err.Error())
	case errors.Is(err, errBusy), errors.Is(err, errNoStream), errors.Is(err, errBufferFull), errors.Is(err, errNoCapacity):
		apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Unavailable, err.Error())
	case errors.Is(err, errNoAnswer):
		apitypes.WriteError(w, http.StatusGatewayTimeout, apitypes.Unavailable, err.Error())
	case clientLeft(r, err):
		apitypes.WriteClientClosed(w)
	default:
		e.logger.ErrorContext(r.Context(), "edge request failed", "host", r.Host, "path", r.URL.Path, "error", err)
		apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Unavailable, "the request could not reach the workload")
	}
}

var (
	errBodyTooLarge = fmt.Errorf("the request body exceeds %d bytes", execution.MaxPayloadBytes)
	errBusy         = errors.New("every container is busy")
	errNoAnswer     = errors.New("the workload did not answer within its timeout")
	errBufferFull   = errors.New("the edge holds too many request bodies; try again")
)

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

func hostFailed(left bool, err error) error {
	if left {
		return err
	}
	return fmt.Errorf("%w: %w", ErrHostFailed, err)
}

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

func clientLeft(r *http.Request, err error) bool {
	_, endedBody := errors.AsType[*bodyError](err)
	return r.Context().Err() != nil && !errors.Is(err, ErrHostFailed) && !endedBody
}

func isPlatformToken(value string) bool {
	_, credential, found := strings.Cut(strings.TrimSpace(value), " ")
	if !found {
		credential = value
	}
	return strings.HasPrefix(strings.TrimSpace(credential), identity.TokenPrefix)
}

type requestBody struct {
	buffered []byte
	stream   io.Reader
	client   *clientBody
	started  bool
	upgrade  bool
	release  func()
}

// failure is the client's body that broke off before it ended, else err. The
// server cancels ctx within the read that finds the client gone, before that
// read returns what it found, so once ctx is done the reading is let finish.
func (b *requestBody) failure(ctx context.Context, err error) error {
	if b.client == nil {
		return err
	}
	if ctx.Err() != nil {
		b.client.settle()
	}
	b.client.mu.Lock()
	defer b.client.mu.Unlock()
	if b.client.failed != nil {
		return &bodyError{b.client.failed}
	}
	return err
}

type clientBody struct {
	r       io.Reader
	rc      *http.ResponseController
	conn    net.Conn
	budget  *bodyBudget
	left    func()
	reading sync.Mutex
	ended   atomic.Bool

	mu       sync.Mutex
	failed   error
	changed  sync.Cond
	ahead    [][]byte
	reserved int64
	readsOn  bool
	stopped  error
	sending  bool
	unread   *connWatch
	done     chan struct{}
}

var errBodyEnded = errors.New("the reading of the request body was ended")

func newClientBody(r *http.Request, rc *http.ResponseController, budget *bodyBudget, left func()) *clientBody {
	b := &clientBody{r: r.Body, rc: rc, conn: connOf(r), budget: budget, left: left, done: make(chan struct{})}
	b.changed.L = &b.mu
	if r.Header.Get("Expect") != "" || r.Header.Get("Upgrade") != "" {
		b.unread = watchConn(b.conn, left)
		close(b.done)
		return b
	}
	b.readsOn = true
	go b.readAhead()
	return b
}

// readAhead reads the body into the edge's budget until it is sent on. A
// proxy that carries many requests on one connection, as the Cloudflare
// tunnel does, sends that connection more only as its requests are read, so
// one waiting body left unread would stall the bodies of the others.
func (b *clientBody) readAhead() {
	defer close(b.done)
	chunk := make([]byte, hostproto.ForwardChunk)
	for {
		b.mu.Lock()
		if b.sending {
			b.stopLocked(nil)
			b.mu.Unlock()
			return
		}
		if !b.budget.reserveWithin(hostproto.ForwardChunk, maxReadAheadBytes) {
			b.unread = watchConn(b.conn, b.left)
			b.stopLocked(nil)
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()
		n, err := b.r.Read(chunk)
		b.budget.used.Add(int64(n - len(chunk)))
		b.mu.Lock()
		if n > 0 {
			b.ahead = append(b.ahead, bytes.Clone(chunk[:n]))
			b.reserved += int64(n)
		}
		if err == nil {
			b.changed.Broadcast()
			b.mu.Unlock()
			continue
		}
		b.stopLocked(err)
		waiting := !b.sending && !b.ended.Load() && !errors.Is(err, io.EOF)
		_, broken := errors.AsType[net.Error](err)
		short := errors.Is(err, io.ErrUnexpectedEOF)
		gone := waiting && (broken || short)
		if short {
			b.failed = err
		}
		if waiting && !gone {
			b.unread = watchConn(b.conn, b.left)
		}
		b.mu.Unlock()
		if gone {
			b.left()
		}
		return
	}
}

func (b *clientBody) stopLocked(err error) {
	b.readsOn, b.stopped = false, err
	b.changed.Broadcast()
}

func (b *clientBody) Read(p []byte) (int, error) {
	b.reading.Lock()
	defer b.reading.Unlock()
	if b.ended.Load() {
		return 0, errBodyEnded
	}
	b.mu.Lock()
	for len(b.ahead) == 0 && b.readsOn {
		b.changed.Wait()
	}
	if len(b.ahead) > 0 {
		n := copy(p, b.ahead[0])
		if b.ahead[0] = b.ahead[0][n:]; len(b.ahead[0]) == 0 {
			b.ahead = b.ahead[1:]
		}
		b.reserved -= int64(n)
		b.budget.used.Add(-int64(n))
		b.mu.Unlock()
		return n, nil
	}
	n, err := 0, b.stopped
	b.mu.Unlock()
	if err == nil {
		n, err = b.r.Read(p)
	}
	if err != nil && !errors.Is(err, io.EOF) && (!b.ended.Load() || !errors.Is(err, os.ErrDeadlineExceeded)) {
		b.mu.Lock()
		b.failed = err
		b.mu.Unlock()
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
	<-b.done
}

func (b *clientBody) start() {
	b.mu.Lock()
	b.sending = true
	b.mu.Unlock()
	b.unwatch()
}

func (b *clientBody) unwatch() {
	b.mu.Lock()
	watch := b.unread
	b.unread = nil
	b.mu.Unlock()
	watch.stop(time.Time{})
}

func (b *clientBody) settle() {
	b.mu.Lock()
	reads := b.readsOn
	b.mu.Unlock()
	if reads {
		b.end()
	}
	<-b.done
}

func (b *clientBody) release() {
	b.settle()
	b.unwatch()
	b.mu.Lock()
	b.budget.used.Add(-b.reserved)
	b.ahead, b.reserved = nil, 0
	b.mu.Unlock()
}

func (b *requestBody) resendable() bool { return b.stream == nil || !b.started }

func (b *requestBody) empty() bool { return b.stream == nil && len(b.buffered) == 0 }

const maxBufferedBodyBytes = 512 << 20

type bodyBudget struct{ used atomic.Int64 }

// Bodies read ahead while they wait leave the rest of the budget to bodies
// the edge must hold to send them.
const maxReadAheadBytes = maxBufferedBodyBytes / 2

func (b *bodyBudget) reserve(n int64) bool { return b.reserveWithin(n, maxBufferedBodyBytes) }

func (b *bodyBudget) reserveWithin(n, limit int64) bool {
	if b.used.Add(n) > limit {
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
// client leave only once the body is read to its end, so while a body is
// left unread here its connection is watched instead, and left is called if
// the client leaves meanwhile.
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
		_ = rc.EnableFullDuplex()
		client := newClientBody(r, rc, &e.bodies, left)
		body.client, body.stream = client, client
		body.release = client.release
	}
	if err != nil {
		body.release()
		return nil, err
	}
	return body, nil
}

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
	policy := execution.RetryPolicy{MaxAttempts: 1}
	if t.workload.kind == apitypes.WorkloadKindEndpoint {
		policy = execution.RetryPolicyOf(t.release.spec)
	}
	var held, turnedAway *lease
	defer func() {
		if held != nil {
			held.end()
		}
	}()
	for attempt, tries, notRunning := 1, 0, 0; ; tries++ {
		next, err := e.tracedAcquire(ctx, t, deadline, turnedAway)
		if err != nil {
			e.fail(w, r, body.failure(ctx, err))
			return
		}
		held, turnedAway = next, nil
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
				apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Unavailable, "the workload's container failed: "+refusal.GetMessage())
				return
			}
			if gone {
				notRunning++
				e.markChanged(t.workload.id)
			}
			if body.resendable() && notRunning <= maxNotRunningTries {
				turnedAway = held
				continue
			}
			held.turnedAway()
			e.fail(w, r, errBusy)
			return
		}
		status := int(ex.first.GetHead().GetStatus())
		failed := (status < 200 || status >= 400) && status != http.StatusSwitchingProtocols
		delay := policy.NextAttemptDelay(attempt + 1)
		if failed && policy.Retries(execution.FailureUserError, attempt, policy.MaxAttempts) && body.resendable() && time.Now().Add(delay).Before(deadline) {
			held.end()
			ex.close()
			attempt++
			if !hostproto.Sleep(ctx, delay) {
				e.fail(w, r, fmt.Errorf("wait to retry the request: %w", ctx.Err()))
				return
			}
			continue
		}
		e.respond(w, r, ex)
		return
	}
}

func (e *Edge) tracedAcquire(ctx context.Context, t target, deadline time.Time, turnedAway *lease) (*lease, error) {
	ctx, span := telemetry.Start(ctx, "edge.acquire", trace.WithAttributes(attribute.String(telemetry.AttrRelease, t.release.id.String())))
	l, err := e.acquire(ctx, t, deadline, turnedAway)
	if err == nil {
		span.SetAttributes(telemetry.Container(l.slot.id.String()), attribute.Bool("lazycloud.cold", l.cold))
		if l.cold {
			span.AddLink(trace.Link{SpanContext: telemetry.SpanContextOf(l.slot.traceparent)})
		}
	}
	telemetry.Fail(span, err)
	return l, err
}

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
	stream   *parkedStream
	body     *requestBody
	rc       *http.ResponseController
	first    *hostproto.ForwardUp
	sending  chan struct{}
	started  bool
	stop     func() bool
	stayed   bool
	deadline time.Time
	unbound  func() bool
	left     *connWatch
}

func at(deadline time.Time, f func()) (stop func() bool) {
	if deadline.IsZero() {
		return func() bool { return false }
	}
	return time.AfterFunc(time.Until(deadline), f).Stop
}

func (e *Edge) exchange(ctx context.Context, host uuid.UUID, head *hostproto.RequestHead, rc *http.ResponseController, body *requestBody, deadline time.Time) (*exchangeState, error) {
	p, err := e.stream(ctx, host)
	if err != nil {
		return nil, body.failure(ctx, err)
	}
	ex := &exchangeState{stream: p, body: body, rc: rc, sending: make(chan struct{}), deadline: deadline}
	ex.stop = context.AfterFunc(ctx, func() { p.finish(status.Error(codes.Canceled, "the client left")) })
	held := p.heldBodies == admitsHeldBodies && head.GetHttp() != nil && !body.upgrade && !body.empty()
	head.Held = held
	if err := p.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Head{Head: head}}); err != nil {
		ex.close()
		return nil, body.failure(ctx, fmt.Errorf("send request head: %w", err))
	}
	send := func() {
		if body.client != nil && !body.upgrade {
			body.client.start()
		}
		ex.started, body.started = true, true
		go func() {
			defer close(ex.sending)
			if sendRequestBody(p, body) != nil && body.failure(ctx, nil) != nil {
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
		if failed := body.failure(ctx, nil); failed != nil {
			return nil, failed
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			if ex.started {
				return nil, errNoAnswer
			}
			return nil, errNoCapacity
		}
		if relayed, ok := p.stream.(*relayedStream); ok && relayed.refused(err) {
			e.forgetPeer(host)
			ex.first = hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, err.Error())
			return ex, nil
		}
		return nil, hostFailed(left, fmt.Errorf("receive response head: %w", err))
	}
	ex.first = first
	return ex, nil
}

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
