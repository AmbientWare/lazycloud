package lazycloud

import (
	"cmp"
	"context"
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
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/AmbientWare/lazycloud-go/internal/runnerproto"
)

const (
	maxEndpointBody    = 16 << 20
	maxRealtimeMessage = 16 << 20
	// Longer than the supervisor keeps an idle connection, so it never reuses
	// one this server is closing.
	idleConnectionTimeout = 10 * time.Minute
	requestHeaderTimeout  = 30 * time.Second
)

// serveHTTP answers requests until the supervisor closes the frame socket or
// terminates the process, and then finishes the ones it has. The supervisor
// kills a process that takes too long over them.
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

// requestHandler gives each request its output and its caller's address.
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
		ctx := r.Context()
		defer func() {
			value := recover()
			if value == nil {
				return
			}
			if value != http.ErrAbortHandler { //nolint:errorlint // net/http compares this value the same way.
				logFailure(ctx, &panicError{value: value, stack: debug.Stack()})
			}
			panic(http.ErrAbortHandler)
		}()
		next.ServeHTTP(w, r)
	})
}

func logFailure(ctx context.Context, err error) {
	_, _ = io.WriteString(ErrorOutput(ctx), traceback(err))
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
	ctx := r.Context()
	result, err := recovered(func() (any, error) { return call(ctx, arguments) })
	if invalid, ok := err.(invalidInputError); ok { //nolint:errorlint // A handler's own error may wrap one from a call it made.
		return errorResponse(http.StatusBadRequest, invalid.message)
	}
	status, header := 0, http.Header{}
	var body []byte
	if err == nil {
		if replied, ok := result.(replier); ok {
			status, header, result = replied.reply()
		}
		var contentType string
		contentType, body, err = responseBody(result)
		header = withContentType(header, contentType)
	}
	if err != nil {
		logFailure(ctx, err)
		return errorResponse(http.StatusInternalServerError, fmt.Sprintf("%s: %v", errorType(err), err))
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

func responseBody(result any) (contentType string, body []byte, err error) {
	if value := reflect.ValueOf(result); value.IsValid() && !ownsJSON(value.Type()) {
		switch {
		case value.Kind() == reflect.String:
			return "text/plain; charset=utf-8", []byte(value.String()), nil
		case value.Kind() == reflect.Slice && isBytes(value.Type()):
			return "application/octet-stream", value.Bytes(), nil
		}
	}
	body, err = encodeResult(result)
	return "application/json", body, err
}

// requestArguments reads a call from a request: a JSON object holds args and
// kwargs or the keyword arguments themselves, and the query adds to them.
func requestArguments(r *http.Request) (callArguments, error) {
	arguments := callArguments{Kwargs: map[string]jsontext.Value{}}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEndpointBody+1))
	if err != nil {
		return arguments, fmt.Errorf("client disconnected: %w", err)
	}
	if len(body) > maxEndpointBody {
		return arguments, fmt.Errorf("request body exceeds %d bytes", maxEndpointBody)
	}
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
	query, _ := url.ParseQuery(r.URL.RawQuery) // Pairs it cannot read are left out.
	for name, values := range query {
		coerced := make([]jsontext.Value, len(values))
		for i, value := range values {
			if coerced[i], err = queryValue(value); err != nil {
				return arguments, err
			}
		}
		arguments.Kwargs[name] = coerced[0]
		if len(coerced) > 1 {
			if arguments.Kwargs[name], err = json.Marshal(coerced); err != nil {
				return arguments, fmt.Errorf("read the query: %w", err)
			}
		}
	}
	return arguments, nil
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

// queryValue is a JSON number when value is written as one, and text otherwise.
func queryValue(value string) (jsontext.Value, error) {
	number := jsontext.Value(strings.TrimSpace(value))
	if number.Kind() == jsontext.KindNumber && number.IsValid() {
		return number, nil
	}
	text, err := jsontext.AppendQuote(nil, value)
	if err != nil {
		return nil, fmt.Errorf("read the query: %w", err)
	}
	return text, nil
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
		defer func() { _ = socket.CloseNow() }()
		socket.SetReadLimit(maxRealtimeMessage)
		// A message the handler has is answered before the server's stop, which
		// ends the request's context, closes the socket.
		var answering sync.Mutex
		defer context.AfterFunc(r.Context(), func() {
			answering.Lock()
			defer answering.Unlock()
			_ = socket.Close(websocket.StatusServiceRestart, "")
		})()
		connected := context.WithoutCancel(r.Context())
		for {
			_, data, err := socket.Read(connected)
			if err != nil {
				return
			}
			_, err = recovered(func() (None, error) {
				answering.Lock()
				defer answering.Unlock()
				// Ends when the results are sent or the caller left, so what
				// feeds a stream can stop.
				ctx, cancel := context.WithCancel(connected)
				defer cancel()
				in, err := readMessage[In](d, data)
				if err != nil {
					return None{}, err
				}
				out, err := handler(ctx, in)
				if err != nil {
					return None{}, err
				}
				return None{}, sendMessages(ctx, socket, out)
			})
			if err != nil {
				logFailure(connected, err)
				_ = socket.Close(websocket.StatusInternalError, "the handler failed")
				return
			}
		}
	})
}

func readMessage[In any](d *decoder, data []byte) (In, error) {
	var in In
	switch in := any(&in).(type) {
	case *None:
	case *string:
		*in = string(data)
	case *[]byte:
		*in = data
	default:
		if err := json.Unmarshal(data, in, d.options); err != nil {
			return *new(In), argumentError("message", err)
		}
	}
	return in, nil
}

// sendMessages sends what a realtime handler returned, or each value of a
// stream.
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

// received ranges over a channel until it closes or ctx ends.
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

func sendMessage(ctx context.Context, socket *websocket.Conn, value any) error {
	if _, none := value.(None); none || value == nil {
		return nil
	}
	kind := websocket.MessageText
	contentType, body, err := responseBody(value)
	if err != nil {
		return err
	}
	if contentType == "application/octet-stream" {
		kind = websocket.MessageBinary
	}
	if err := socket.Write(ctx, kind, body); err != nil {
		return fmt.Errorf("send a message: %w", err)
	}
	return nil
}

// streamElement is the type of each value a realtime result streams.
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

// messageTypes refuses a realtime handler whose messages have no JSON form.
func messageTypes[In, Out any]() error {
	in, out := reflect.TypeFor[In](), reflect.TypeFor[Out]()
	if element, streams := streamElement(out); streams {
		out = element
	}
	var problems []error
	for _, t := range []reflect.Type{in, out} {
		if !isBytes(t) {
			_, err := schemaOf(t)
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}
