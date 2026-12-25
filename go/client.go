package lazycloud

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	userAgent  = "lazycloud-go"
	taskHeader = "LazyCloud-Task"
	socketURL  = "http://container"

	answerWait = 30 * time.Second
	// The platform writes a blank line into a followed stream every 15 seconds.
	streamWait = 45 * time.Second
	// maxHold is how long the platform is asked to hold a request that waits.
	maxHold = 30 * time.Second

	// The platform refuses a value over 16 MiB, which a line or an answer
	// carries with the task it belongs to.
	maxLineBytes  = 32 << 20
	maxBodyBytes  = 64 << 20
	maxErrorBytes = 1 << 20
	maxErrorText  = 500

	maxRetryDelay = 8 * time.Second
	readPatience  = 10 * time.Minute
)

var errNoProgress = errors.New("the other side stopped answering")

// encodeAPI writes a value of the public API, which refuses null where a list
// or an object belongs.
func encodeAPI(value any) ([]byte, error) {
	return jsonv2.Marshal(value, json.DefaultOptionsV1(), jsonv2.FormatNilSliceAsNull(false), jsonv2.FormatNilMapAsNull(false)) //nolint:wrapcheck // Callers say what they encode.
}

// apiRequest is one operation in a workspace.
type apiRequest struct {
	method string
	path   []string
	query  url.Values
	header http.Header
	// body is sent as JSON, or as it is when it is an outgoing content.
	body any
	// hold is how long the platform may take before it answers.
	hold time.Duration
}

// content is a body that can be read again when a request is sent again.
type content struct {
	size int64
	open func() io.Reader
}

func bytesContent(data []byte) content {
	return content{size: int64(len(data)), open: func() io.Reader { return bytes.NewReader(data) }}
}

func query(pairs ...string) url.Values {
	values := url.Values{}
	for pair := range slices.Chunk(pairs, 2) {
		if name, value := pair[0], pair[1]; value != "" {
			values.Set(name, value)
		}
	}
	return values
}

// ask answers one operation in the workspace ctx selects.
func ask[T any](ctx context.Context, r apiRequest) (T, error) {
	c, err := connect(ctx)
	if err != nil {
		var none T
		return none, err
	}
	return fetch[T](ctx, c, r)
}

// tell is ask for an operation whose answer says nothing more.
func tell(ctx context.Context, r apiRequest) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return c.tell(ctx, r)
}

func fetch[T any](ctx context.Context, c platform, r apiRequest) (T, error) {
	var value T
	response, err := c.open(ctx, r, answerWait)
	if err != nil {
		return value, err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := readBounded(response.Body, maxBodyBytes)
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return value, fmt.Errorf("%s %s has an answer this SDK cannot read: %w", r.method, response.Request.URL.Path, err)
	}
	return value, nil
}

func (c platform) tell(ctx context.Context, r apiRequest) error {
	response, err := c.open(ctx, r, answerWait)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

// list yields every item of a paged operation.
func list[P, T any](ctx context.Context, r apiRequest, read func(P) ([]T, *string)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var none T
		c, err := connect(ctx)
		if err != nil {
			yield(none, err)
			return
		}
		if r.query == nil {
			r.query = url.Values{}
		}
		for {
			page, err := fetch[P](ctx, c, r)
			if err != nil {
				yield(none, err)
				return
			}
			items, next := read(page)
			for _, item := range items {
				if !yield(item, nil) {
					return
				}
			}
			if next == nil || *next == "" {
				return
			}
			r.query.Set("cursor", *next)
		}
	}
}

func (c platform) open(ctx context.Context, r apiRequest, wait time.Duration) (*http.Response, error) {
	out := outgoing{method: r.method, header: http.Header{}, wait: wait + r.hold, client: http.Client{CheckRedirect: noRedirect}}
	for name, values := range r.header {
		out.header[name] = values
	}
	out.header.Set("User-Agent", userAgent)
	base := c.endpoint
	if c.socket == "" {
		out.header.Set("Authorization", "Bearer "+c.token)
	} else {
		base = socketURL
		out.client.Transport = &http.Transport{
			// One request per connection leaves none open when it ends.
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", c.socket)
			},
		}
		if id := TaskID(ctx); id != "" {
			out.header.Set(taskHeader, id)
		}
	}
	out.url = base + "/v1/workspaces/" + url.PathEscape(c.workspace)
	for _, segment := range r.path {
		out.url += "/" + url.PathEscape(segment)
	}
	if len(r.query) > 0 {
		out.url += "?" + r.query.Encode()
	}
	switch body := r.body.(type) {
	case nil:
	case content:
		out.content = body
		out.header.Set("Content-Type", "application/octet-stream")
	default:
		data, err := encodeAPI(body)
		if err != nil {
			return nil, fmt.Errorf("encode the request: %w", err)
		}
		out.content = bytesContent(data)
		out.header.Set("Content-Type", "application/json")
	}
	response, err := send(ctx, out)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= http.StatusMultipleChoices {
		return nil, refusal(response)
	}
	return response, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// refusal reads and closes an answer that is not a success.
func refusal(response *http.Response) error {
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxErrorBytes))
	if err != nil {
		return fmt.Errorf("HTTP %d: %w", response.StatusCode, err)
	}
	refused := &APIError{StatusCode: response.StatusCode}
	var body api.Error
	if json.Unmarshal(data, &body) == nil && body.Code != "" {
		if body.Refusals != nil {
			return &DeploymentRefusedError{Refusals: *body.Refusals}
		}
		refused.Code, refused.Message = body.Code, body.Message
		return refused
	}
	text := strings.TrimSpace(string(data))
	refused.Message = cmp.Or(text[:min(len(text), maxErrorText)], http.StatusText(response.StatusCode))
	return refused
}

// outgoing is one HTTP request, to the platform or anywhere else.
type outgoing struct {
	client  http.Client
	method  string
	url     string
	header  http.Header
	content content
	// wait bounds each pause of the exchange, never its whole length.
	wait time.Duration
}

// send makes one exchange. The answer's body fails with a ConnectionError,
// like send itself, and ends the exchange when it is closed.
func send(ctx context.Context, out outgoing) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	pause := time.AfterFunc(out.wait, func() { cancel(errNoProgress) })
	watched := &exchange{ctx: ctx, out: out, pause: pause, end: func() { pause.Stop(); cancel(nil) }}
	request, err := http.NewRequestWithContext(ctx, out.method, out.url, nil)
	if err != nil {
		watched.end()
		return nil, fmt.Errorf("make the request: %w", err)
	}
	request.Header = out.header
	if out.content.size > 0 {
		// GetBody lets the transport use another connection when the one it
		// kept was closed before it wrote anything.
		request.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(&watchedReader{exchange: watched, reader: out.content.open()}), nil
		}
		request.Body, _ = request.GetBody()
		request.ContentLength = out.content.size
	}
	response, err := out.client.Do(request)
	if err != nil {
		defer watched.end()
		return nil, watched.failure(err)
	}
	pause.Stop()
	response.Body = &watchedBody{exchange: watched, body: response.Body}
	return response, nil
}

type exchange struct {
	ctx   context.Context
	out   outgoing
	pause *time.Timer
	end   func()
}

func (e *exchange) failure(err error) error {
	if changed, ok := errors.AsType[*LocalFileChangedError](err); ok {
		return changed
	}
	if e.ctx.Err() != nil {
		err = cause(e.ctx)
	} else if wrapped, ok := errors.AsType[*url.Error](err); ok {
		err = wrapped.Err
	}
	// A presigned URL's query is a credential.
	address, _, _ := strings.Cut(e.out.url, "?")
	return &ConnectionError{Method: e.out.method, URL: address, Err: err}
}

type watchedReader struct {
	exchange *exchange
	reader   io.Reader
}

func (r *watchedReader) Read(p []byte) (int, error) {
	r.exchange.pause.Reset(r.exchange.out.wait)
	return r.reader.Read(p)
}

type watchedBody struct {
	exchange *exchange
	body     io.ReadCloser
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.exchange.pause.Reset(b.exchange.out.wait)
	n, err := b.body.Read(p)
	b.exchange.pause.Stop()
	if err != nil && !errors.Is(err, io.EOF) {
		return n, b.exchange.failure(err)
	}
	return n, err
}

func (b *watchedBody) Close() error {
	defer b.exchange.end()
	return b.body.Close()
}

func readBounded(source io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(source, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("the content is over %d bytes", limit)
	}
	return data, nil
}

func isTransient(err error) bool {
	if refused, ok := errors.AsType[*APIError](err); ok {
		return refused.StatusCode == http.StatusBadGateway ||
			refused.StatusCode == http.StatusServiceUnavailable ||
			refused.StatusCode == http.StatusGatewayTimeout
	}
	_, lost := errors.AsType[*ConnectionError](err)
	return lost
}

// budget is when retrying gives up: after so many attempts, or once attempts
// have failed for so long.
type budget struct {
	delay    time.Duration
	attempts int
	within   time.Duration
}

func (c platform) reads() budget { return budget{delay: c.retryDelay, within: readPatience} }

// retry repeats a call that is safe to make twice until it succeeds, fails
// for a reason that will not pass, or spends its budget.
func retry[T any](ctx context.Context, limit budget, call func() (T, error)) (T, error) {
	var failing time.Time
	for attempt := 1; ; attempt++ {
		value, err := call()
		if err == nil || !isTransient(err) || ctx.Err() != nil {
			return value, err
		}
		if attempt == 1 {
			failing = time.Now()
		}
		if attempt == limit.attempts || (limit.within > 0 && time.Since(failing) >= limit.within) {
			return value, err
		}
		if pause(ctx, min(limit.delay<<min(attempt-1, 10), maxRetryDelay)) != nil {
			return value, fmt.Errorf("%w; the last attempt failed: %w", cause(ctx), err)
		}
	}
}

// cause is why ctx ended: the caller's own reason when it gave one.
func cause(ctx context.Context) error {
	return context.Cause(ctx) //nolint:wrapcheck // It is the caller's error.
}

func pause(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return cause(ctx)
	case <-timer.C:
		return nil
	}
}

// lines reads a stream of JSON values, one per line.
type lines struct {
	body    io.Closer
	scanner *bufio.Scanner
	source  string
}

func (c platform) stream(ctx context.Context, r apiRequest) (*lines, error) {
	response, err := c.open(ctx, r, streamWait) //nolint:bodyclose // lines closes it.
	if err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(nil, maxLineBytes)
	return &lines{body: response.Body, scanner: scanner, source: strings.Join(r.path, "/")}, nil
}

// next reads the next value, or io.EOF once the stream ended as it should.
func (l *lines) next(into any) error {
	for {
		found := l.scanner.Scan()
		// A line a lost connection cut short is not a value.
		if err := l.scanner.Err(); err != nil {
			return fmt.Errorf("read %s: %w", l.source, err)
		}
		if !found {
			return io.EOF
		}
		// Blank lines only keep the connection open.
		if line := l.scanner.Bytes(); len(line) > 0 {
			if err := json.Unmarshal(line, into); err != nil {
				return fmt.Errorf("%s has a line this SDK cannot read: %w", l.source, err)
			}
			return nil
		}
	}
}

func (l *lines) close() { _ = l.body.Close() }

// LogEntry is one line of a task's, container's, database's or image build's
// output. Only a task's has a TaskId.
type LogEntry = api.LogEntry

// LogQuery selects log entries: all that are stored, or what its fields say.
type LogQuery struct {
	// Tail starts with only this many of the last entries, at most 1000.
	Tail int
	// After skips the entries up to this Id.
	After int64
	// Follow waits for new entries until what writes them has ended.
	Follow bool
}

// logs yields a log's entries, opening the stream again after the last one
// when the connection is lost.
func (c platform) logs(ctx context.Context, q LogQuery, path ...string) iter.Seq2[LogEntry, error] {
	return func(yield func(LogEntry, error) bool) {
		var stream *lines
		end := func() {
			if stream != nil {
				stream.close()
				stream = nil
			}
		}
		defer end()
		next := func() (LogEntry, error) {
			var entry LogEntry
			if stream == nil {
				r := apiRequest{method: http.MethodGet, path: path, query: query("after", strconv.FormatInt(q.After, 10))}
				if q.Tail > 0 {
					r.query.Set("tail", strconv.Itoa(q.Tail))
				}
				if q.Follow {
					r.query.Set("follow", "true")
				}
				opened, err := c.stream(ctx, r)
				if err != nil {
					return entry, err
				}
				stream = opened
			}
			err := stream.next(&entry)
			if err != nil {
				end()
			}
			return entry, err
		}
		for {
			entry, err := retry(ctx, c.reads(), next)
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(LogEntry{}, err)
				return
			}
			q.After, q.Tail = entry.ID, 0
			if !yield(entry, nil) {
				return
			}
		}
	}
}
