package lazycloud

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/AmbientWare/lazycloud-go/internal/runnerproto"
)

const (
	maxEndpointBody       = 16 << 20
	maxRealtimeMessage    = 16 << 20
	maxCloseReasonBytes   = 123 // RFC 6455, section 5.5.
	waitingMessages       = 16
	idleConnectionTimeout = 10 * time.Minute
	// Proxies on the way drop a connection that carries nothing. These are the
	// times the Python runner's server uses.
	pingInterval         = 20 * time.Second
	pingTimeout          = 20 * time.Second
	requestHeaderTimeout = 30 * time.Second
)

func serveHTTP(c *connection, work loadedWork, kind runnerproto.HttpKind, listener net.Listener) (int, error) {
	handler := work.serve
	if kind == runnerproto.Endpoint && work.call != nil {
		handler = endpointHandler(work.call)
	}
	if handler == nil {
		return c.loadFailed(fmt.Errorf("%s cannot serve as %s", work.startup.Handler, kind))
	}
	terminated, ignore := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer ignore()
	sockets := &upgraded{next: c.requestHandler(handler)}
	sockets.stopping, sockets.stop = context.WithCancel(context.Background())
	defer sockets.stop()
	server := &http.Server{
		Handler:           sockets,
		IdleTimeout:       idleConnectionTimeout,
		ReadHeaderTimeout: requestHeaderTimeout,
		ErrorLog:          log.New(os.Stderr, "", log.LstdFlags),
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	if err := c.send(runnerproto.Loaded{Type: runnerproto.LoadedTypeLoaded}, nil); err != nil {
		return 0, err
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_, _ = io.Copy(io.Discard, c.socket)
	}()
	select {
	case err := <-served:
		return 0, fmt.Errorf("serve requests: %w", err)
	case <-closed:
	case <-terminated.Done():
	}
	sockets.stop()
	if err := server.Shutdown(context.Background()); err != nil {
		return 0, fmt.Errorf("finish requests: %w", err)
	}
	sockets.open.Wait()
	return 0, nil
}

// upgraded ends the contexts of WebSocket requests when the server stops, and
// counts the open ones. An http.Server does neither for a connection it handed
// over.
type upgraded struct {
	next     http.Handler
	stopping context.Context
	stop     context.CancelFunc
	open     sync.WaitGroup
}

func (u *upgraded) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		u.open.Add(1)
		defer u.open.Done()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(u.stopping, cancel)() //nolint:contextcheck // The server stops, not the caller.
		r = r.WithContext(ctx)
	}
	u.next.ServeHTTP(w, r)
}

func (c *connection) requestHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if client, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ","); client != "" {
			r.RemoteAddr = net.JoinHostPort(strings.TrimSpace(client), "0")
		}
		if id := strings.TrimSpace(r.Header.Get("X-Request-Id")); id != "" {
			output := c.routedOutput(runnerproto.Output{Type: runnerproto.OutputTypeOutput, RequestId: &id})
			defer output.close()
			r = r.WithContext(withAttempt(r.Context(), "", "", output))
		}
		ctx, answer := r.Context(), &webAnswer{ResponseWriter: w}
		defer func() {
			value := recover()
			if value == nil {
				return
			}
			if value != http.ErrAbortHandler { //nolint:errorlint // net/http compares this value the same way.
				logFailure(ctx, &panicError{value: value, stack: userStack()})
				if !answer.started {
					http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
					return
				}
			}
			panic(http.ErrAbortHandler)
		}()
		next.ServeHTTP(answer, r)
	})
}

// webAnswer knows whether a web app began to answer. It keeps the interfaces
// net/http's own writer has, which web frameworks look for.
type webAnswer struct {
	http.ResponseWriter

	started bool
}

func (a *webAnswer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

func (a *webAnswer) WriteHeader(status int) {
	a.started = a.started || status >= http.StatusOK || status == http.StatusSwitchingProtocols
	a.ResponseWriter.WriteHeader(status)
}

func (a *webAnswer) Write(data []byte) (int, error) {
	a.started = true
	return a.ResponseWriter.Write(data)
}

func (a *webAnswer) ReadFrom(from io.Reader) (int64, error) {
	a.started = true
	return io.Copy(a.ResponseWriter, from) //nolint:wrapcheck // The web app gets its stream's own error.
}

func (a *webAnswer) Flush() {
	a.started = true
	_ = http.NewResponseController(a.ResponseWriter).Flush()
}

func (a *webAnswer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	a.started = true
	return http.NewResponseController(a.ResponseWriter).Hijack() //nolint:wrapcheck // The connection's own error.
}

func logFailure(ctx context.Context, err error) {
	_, _ = io.WriteString(ErrorOutput(ctx), reportOf(err).traceback())
}

type requestKey struct{}

// Request is the HTTP request an endpoint answers, or the one that opened a
// realtime handler's connection. Its Body holds an endpoint's body as it was
// sent, which a signature is checked against. It is nil in any other context.
func Request(ctx context.Context) *http.Request {
	request, _ := ctx.Value(requestKey{}).(*http.Request)
	return request
}

func endpointHandler(call handlerCall) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		status, header, body := answer(r, call)
		for name, values := range header {
			w.Header()[http.CanonicalHeaderKey(name)] = values
		}
		w.WriteHeader(status)
		// A failed write means the caller left.
		_, _ = w.Write(body)
	})
}

func answer(r *http.Request, call handlerCall) (int, http.Header, []byte) {
	arguments, err := requestArguments(r)
	if err != nil {
		return errorResponse(http.StatusBadRequest, err.Error())
	}
	ctx := context.WithValue(r.Context(), requestKey{}, r)
	status, header := 0, http.Header{}
	body, err := recovered(func() ([]byte, error) {
		result, err := call(ctx, arguments)
		if err != nil {
			return nil, err
		}
		if replied, ok := result.(replier); ok {
			status, header, result = replied.reply()
		}
		contentType, body, err := responseBody(ctx, result)
		header = withContentType(header, contentType)
		return body, err
	})
	if invalid, ok := refusalOf(err); ok {
		return errorResponse(http.StatusBadRequest, invalid.message)
	}
	if err != nil {
		logFailure(ctx, err)
		return errorResponse(http.StatusInternalServerError, reportOf(err).summary())
	}
	switch status = cmp.Or(status, http.StatusOK); {
	case status < http.StatusOK:
		return errorResponse(http.StatusInternalServerError, "endpoint returned an informational response without a final response")
	case status > 599:
		return errorResponse(http.StatusInternalServerError, fmt.Sprintf("endpoint returned the invalid status %d", status))
	}
	return status, header, body
}

func withContentType(header http.Header, contentType string) http.Header {
	merged := http.Header{"Content-Type": {contentType}}
	for name, values := range header {
		merged[http.CanonicalHeaderKey(name)] = values
	}
	return merged
}

func errorResponse(status int, message string) (int, http.Header, []byte) {
	// A string map always encodes.
	body, _ := json.Marshal(map[string]string{"error": message}, jsontext.AllowInvalidUTF8(true))
	return status, withContentType(nil, "application/json"), body
}

func responseBody(ctx context.Context, result any) (contentType string, body []byte, err error) {
	if value := reflect.ValueOf(result); value.IsValid() && !ownsJSON(value.Type()) {
		switch {
		case value.Kind() == reflect.String:
			return "text/plain; charset=utf-8", []byte(value.String()), nil
		case value.Kind() == reflect.Slice && isBytes(value.Type()):
			return "application/octet-stream", value.Bytes(), nil
		}
	}
	body, err = encodeResult(ctx, result)
	return "application/json", body, err
}

func requestArguments(r *http.Request) (callArguments, error) {
	arguments := callArguments{Kwargs: map[string]jsontext.Value{}}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEndpointBody+1))
	if err != nil {
		return arguments, fmt.Errorf("client disconnected: %w", err)
	}
	if len(body) > maxEndpointBody {
		return arguments, fmt.Errorf("request body exceeds %d bytes", maxEndpointBody)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) > 0 {
		payload := jsontext.Value(body)
		if !payload.IsValid() {
			return arguments, errors.New("invalid request payload")
		}
		if payload.Kind() != jsontext.KindBeginObject {
			return arguments, errors.New("request payload must be a JSON object")
		}
		if arguments, err = bodyArguments(payload); err != nil {
			return arguments, err
		}
	}
	arguments.query = queryArguments(r.URL.RawQuery)
	return arguments, nil
}

// queryArguments reads a query as the platform and the Python runner do,
// leaving no pair out: only & separates pairs, and a % that starts no escape
// is text.
func queryArguments(raw string) url.Values {
	values := url.Values{}
	for pair := range strings.SplitSeq(raw, "&") {
		if pair != "" {
			name, value, _ := strings.Cut(pair, "=")
			name = queryText(name)
			values[name] = append(values[name], queryText(value))
		}
	}
	return values
}

func queryText(raw string) string {
	raw = strings.ReplaceAll(raw, "+", " ")
	text := make([]byte, 0, len(raw))
	for n := 0; n < len(raw); n++ {
		if raw[n] == '%' && n+2 < len(raw) {
			if escaped, err := hex.DecodeString(raw[n+1 : n+3]); err == nil {
				text = append(text, escaped...)
				n += 2
				continue
			}
		}
		text = append(text, raw[n])
	}
	return strings.ToValidUTF8(string(text), "\ufffd")
}

func bodyArguments(payload jsontext.Value) (callArguments, error) {
	var arguments callArguments
	var members map[string]jsontext.Value
	if err := json.Unmarshal(payload, &members); err != nil {
		return arguments, fmt.Errorf("invalid request payload: %w", err)
	}
	args, kwargs := members["args"], members["kwargs"]
	for _, name := range []string{"args", "kwargs", "result_format"} {
		delete(members, name)
	}
	if args.Kind() == jsontext.KindBeginArray {
		if err := json.Unmarshal(args, &arguments.Args); err != nil {
			return arguments, fmt.Errorf("invalid request payload: %w", err)
		}
	}
	arguments.Kwargs = members
	if kwargs.Kind() == jsontext.KindBeginObject {
		arguments.Kwargs = nil
		if err := json.Unmarshal(kwargs, &arguments.Kwargs); err != nil {
			return arguments, fmt.Errorf("invalid request payload: %w", err)
		}
	}
	return arguments, nil
}

func realtimeHandler[In, Out any](handler func(context.Context, In) (Out, error)) http.Handler {
	d := newDecoder()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "not found")
			return
		}
		// The platform's edge checked the caller; browsers on any origin may
		// connect, as they may to a web app.
		socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		socket.SetReadLimit(maxRealtimeMessage)
		var answering sync.Mutex
		defer context.AfterFunc(r.Context(), func() {
			answering.Lock()
			defer answering.Unlock()
			_ = socket.Close(websocket.StatusServiceRestart, "")
		})()
		// The peer's context outlives the request's: a server that stops lets
		// the message it is answering finish.
		peer, gone := context.WithCancel(context.WithValue(context.WithoutCancel(r.Context()), requestKey{}, r))
		listening, left := context.WithCancel(peer)
		sending, unsendable := context.WithCancel(peer)
		defer unsendable()
		messages := make(chan []byte, waitingMessages)
		var queue fullness
		var reading sync.WaitGroup
		reading.Go(func() { keepAlive(peer, socket, &queue) })
		reading.Go(func() {
			defer close(messages)
			defer left()
			for {
				_, data, err := socket.Read(context.WithoutCancel(peer))
				if websocket.CloseStatus(err) != -1 {
					return
				}
				if err != nil {
					gone()
					return
				}
				select {
				case messages <- data:
					continue
				default:
				}
				queue.filled()
				select {
				case messages <- data:
					queue.drained()
				case <-sending.Done():
					gone()
					return
				}
			}
		})
		defer func() {
			gone()
			_ = socket.CloseNow()
			reading.Wait()
		}()
		for data := range messages {
			if r.Context().Err() != nil {
				return
			}
			answered := false
			_, err = recovered(func() (None, error) {
				answering.Lock()
				defer answering.Unlock()
				ctx, cancel := context.WithCancel(peer)
				defer cancel()
				in, err := readMessage[In](ctx, d, data)
				if err != nil {
					return None{}, err
				}
				out, err := handler(ctx, in)
				if err != nil {
					return None{}, err
				}
				answered = true
				// A caller that closed the connection reads no more, which
				// ends a stream that still waits for its next value.
				defer context.AfterFunc(listening, cancel)()
				return None{}, sendMessages(ctx, socket, out)
			})
			if _, unsent := errors.AsType[*unsentError](err); unsent {
				unsendable()
				_ = socket.CloseNow()
				<-listening.Done()
			}
			if peer.Err() != nil {
				return
			}
			if answered && listening.Err() != nil {
				continue
			}
			if refused, ok := refusalOf(err); ok {
				reason := strings.ToValidUTF8(refused.message[:min(len(refused.message), maxCloseReasonBytes)], "")
				_ = socket.Close(websocket.StatusInvalidFramePayloadData, reason)
				return
			}
			if err != nil {
				logFailure(peer, err)
				_ = socket.Close(websocket.StatusInternalError, "the handler failed")
				return
			}
		}
	})
}

// fullness counts each time the queue of messages fills and drains, so its
// count is odd while the queue is full and nothing reads the socket.
type fullness struct{ changes atomic.Int64 }

func (f *fullness) filled()  { f.changes.Add(1) }
func (f *fullness) drained() { f.changes.Add(1) }

func (f *fullness) wasFullSince(before int64) bool {
	return before%2 == 1 || f.changes.Load() != before
}

func keepAlive(peer context.Context, socket *websocket.Conn, queue *fullness) {
	for pause(peer, pingInterval) == nil {
		before := queue.changes.Load()
		err := ping(peer, socket)
		switch {
		case err == nil:
		case !errors.Is(err, context.DeadlineExceeded) || peer.Err() != nil:
			return
		case !queue.wasFullSince(before):
			_ = socket.Close(websocket.StatusInternalError, "keepalive ping timeout")
			return
		}
	}
}

func ping(peer context.Context, socket *websocket.Conn) error {
	ctx, stop := context.WithTimeout(peer, pingTimeout)
	defer stop()
	for {
		// The library gives up sooner while a long message is being sent.
		err := socket.Ping(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return err //nolint:wrapcheck // Only its kind is read.
		}
	}
}

func readMessage[In any](ctx context.Context, d *decoder, data []byte) (In, error) {
	var in In
	switch in := any(&in).(type) {
	case *None:
	case *string:
		if !utf8.Valid(data) {
			return *new(In), invalidInput("invalid argument message: it is not UTF-8 text")
		}
		*in = string(data)
	case *[]byte:
		*in = data
	default:
		if !jsontext.Value(data).IsValid() {
			return *new(In), invalidInput("invalid argument message: it is not JSON")
		}
		if err := json.Unmarshal(data, in, d.options(ctx)); err != nil {
			return *new(In), argumentError("message", err)
		}
	}
	return in, nil
}

func sendMessages(ctx context.Context, socket *websocket.Conn, out any) error {
	stream := reflect.ValueOf(out)
	if out == nil || nillable(stream.Kind()) && stream.IsNil() {
		return nil
	}
	if _, streams := streamElement(stream.Type()); !streams {
		return sendMessage(ctx, socket, out)
	}
	if stream.Kind() == reflect.Chan {
		for value := range received(ctx, stream) {
			if err := sendMessage(ctx, socket, value.Interface()); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if stream.Type().CanSeq2() {
		for value, failure := range stream.Seq2() {
			if err, _ := failure.Interface().(error); err != nil {
				return err
			}
			if err := sendMessage(ctx, socket, value.Interface()); err != nil {
				return err
			}
		}
		return nil
	}
	for value := range stream.Seq() {
		if err := sendMessage(ctx, socket, value.Interface()); err != nil {
			return err
		}
	}
	return nil
}

func nillable(kind reflect.Kind) bool {
	return kind == reflect.Pointer || kind == reflect.Chan || kind == reflect.Func
}

func received(ctx context.Context, channel reflect.Value) iter.Seq[reflect.Value] {
	cases := []reflect.SelectCase{
		{Dir: reflect.SelectRecv, Chan: channel},
		{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())},
	}
	return func(yield func(reflect.Value) bool) {
		for {
			chosen, value, ok := reflect.Select(cases)
			if chosen != 0 || !ok || !yield(value) {
				return
			}
		}
	}
}

type unsentError struct{ err error }

func (e *unsentError) Error() string { return "send a message: " + e.err.Error() }
func (e *unsentError) Unwrap() error { return e.err }

func sendMessage(ctx context.Context, socket *websocket.Conn, value any) error {
	if _, none := value.(None); none || value == nil {
		return nil
	}
	kind := websocket.MessageText
	contentType, body, err := responseBody(ctx, value)
	if err != nil {
		return err
	}
	if contentType == "application/octet-stream" {
		kind = websocket.MessageBinary
	}
	if err := socket.Write(ctx, kind, body); err != nil {
		return &unsentError{err}
	}
	return nil
}

func streamElement(t reflect.Type) (reflect.Type, bool) {
	switch {
	case t.Kind() == reflect.Chan && t.ChanDir() != reflect.SendDir:
		return t.Elem(), true
	case t.Kind() == reflect.Func && t.CanSeq():
		return t.In(0).In(0), true
	case t.Kind() == reflect.Func && t.CanSeq2() && t.In(0).In(1) == reflect.TypeFor[error]():
		return t.In(0).In(0), true
	}
	return nil, false
}

func messageTypes[In, Out any]() error {
	in, out := reflect.TypeFor[In](), reflect.TypeFor[Out]()
	if element, streams := streamElement(out); streams {
		out = element
	}
	var unread, unsent error
	if !isBytes(in) {
		_, unread = newSchemaBuilder().whole(in, schemaHints{})
	}
	if !isBytes(out) {
		_, unsent = schemaOfResult(out, false)
	}
	return errors.Join(unread, unsent)
}
