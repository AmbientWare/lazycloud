package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/runnerproto"
)

// BusyHeader marks the supervisor's own 503: every worker of the container is
// at its concurrency, or the container is draining or reloading. Nothing
// reached the workload, so the caller may send the request elsewhere.
const BusyHeader = "Lazycloud-Busy"

// Busy reasons in BusyHeader.
const (
	BusyFull     = "full"
	BusyDraining = "draining"
)

func (sl *slot) serveHTTP(ctx context.Context, p *runnerProcess, cfg *hostproto.Configure) (bool, error) {
	stop := context.AfterFunc(ctx, p.terminate)
	defer stop()
	if loadErr := p.load(cfg, 1); loadErr != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("load handler: %w", ctx.Err())
		}
		sl.sup.loadFailed(loadErr)
		return false, ErrLoadFailed
	}
	p.readers.Go(func() { sl.readHTTPOutput(ctx, p) })
	sl.http.open(p.httpAddr, max(1, int(cfg.GetHttp().GetConcurrency())))
	defer sl.http.stopAccepting()
	sl.sup.slotLoaded(sl)
	loaded := time.Now()
	select {
	case <-ctx.Done():
		return false, fmt.Errorf("serve requests: %w", ctx.Err())
	case <-p.done:
		sl.http.stopAccepting()
		if !hostproto.Sleep(ctx, time.Second-time.Since(loaded)) {
			return false, fmt.Errorf("restart runner: %w", ctx.Err())
		}
		return true, nil
	case <-sl.sup.drain:
		sl.http.stopAccepting()
		sl.http.waitIdle(ctx, p.done)
		return false, nil
	case <-sl.reload:
		sl.http.stopAccepting()
		sl.http.waitIdle(ctx, p.done)
		return true, nil
	}
}

func (sl *slot) readHTTPOutput(ctx context.Context, p *runnerProcess) {
	held := heldOutput{}
	for {
		frame, err := p.read()
		if err != nil {
			break
		}
		if frame.Type != runnerproto.FrameOutput {
			continue
		}
		var out runnerproto.Output
		if err := frame.Decode(&out); err != nil || out.RequestId == nil {
			continue
		}
		sl.sup.pushOutputFrame(held, heldKey{request: *out.RequestId}, out.Stream, frame.Payload)
		if sl.sup.out.waitOutputSpace(ctx) != nil {
			return
		}
	}
	sl.sup.flushHeld(held, func(heldKey) bool { return true })
}

type heldOutput map[heldKey]string

type heldKey struct {
	attempt, request string
	stream           hostproto.LogStream
}

func (s *Supervisor) pushOutputFrame(held heldOutput, key heldKey, stream runnerproto.OutputStream, payload []byte) {
	key.stream = hostproto.LogStream_LOG_STREAM_STDOUT
	if stream == runnerproto.Stderr {
		key.stream = hostproto.LogStream_LOG_STREAM_STDERR
	}
	pending := held[key]
	text := s.redact.stream(&pending, strings.ToValidUTF8(string(payload), "\uFFFD"), false)
	if pending == "" {
		delete(held, key)
	} else {
		held[key] = pending
	}
	s.pushOutputLines(key.attempt, key.request, key.stream, text)
}

func (s *Supervisor) flushHeld(held heldOutput, match func(heldKey) bool) {
	for key, text := range held {
		if match(key) {
			s.pushOutputLines(key.attempt, key.request, key.stream, text)
			delete(held, key)
		}
	}
}

func (s *Supervisor) pushOutputLines(attempt, request string, stream hostproto.LogStream, text string) {
	if text == "" {
		return
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		s.out.push(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Output{Output: &hostproto.OutputChunk{
			AttemptId: attempt, RequestId: request, Stream: stream, Data: line, Time: timestamppb.Now(),
		}}})
	}
}

type httpFront struct {
	sup         *Supervisor
	concurrency int
	path        string

	mu     sync.Mutex
	server *http.Server
	err    error
	served sync.WaitGroup
}

func (s *Supervisor) listenHTTP(ctx context.Context, cfg *hostproto.Configure) (*httpFront, error) {
	path := cfg.GetHttpSocket()
	if path == "" {
		return nil, errors.New("configure has http but no http_socket")
	}
	f := &httpFront{sup: s, concurrency: max(1, int(cfg.GetHttp().GetConcurrency())), path: path}
	if err := f.reopen(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *httpFront) reopen(ctx context.Context) error {
	if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale http socket: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", f.path)
	if err != nil {
		return fmt.Errorf("listen on http socket: %w", err)
	}
	if err := os.Chmod(f.path, hostproto.AnyUserSocketMode); err != nil {
		_ = listener.Close()
		return fmt.Errorf("chmod http socket: %w", err)
	}
	server := &http.Server{Handler: f, ReadHeaderTimeout: 30 * time.Second}
	f.mu.Lock()
	f.server = server
	f.mu.Unlock()
	f.served.Go(func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			f.mu.Lock()
			if f.err == nil {
				f.err = fmt.Errorf("serve http: %w", err)
			}
			f.mu.Unlock()
		}
	})
	return nil
}

func (f *httpFront) release() {
	f.mu.Lock()
	server := f.server
	f.server = nil
	f.mu.Unlock()
	if server != nil {
		_ = server.Close()
	}
	f.served.Wait()
}

func (f *httpFront) close() error {
	f.release()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *httpFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// An answer does not wait for the request's body: a refusal goes back
	// while the agent still holds it, the workload may answer before it
	// read it all, and a streamed body arrives while the answer goes back.
	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex()
	if f.sup.isDraining() {
		w.Header().Set(BusyHeader, BusyDraining)
		http.Error(w, "the container is draining", http.StatusServiceUnavailable)
		return
	}
	worker := f.sup.workers.acquire(f.concurrency)
	if worker == nil {
		w.Header().Set(BusyHeader, BusyFull)
		http.Error(w, "every worker of the container is busy", http.StatusServiceUnavailable)
		return
	}
	defer worker.release()
	if r.Header.Get(hostproto.AdmitHeader) != "" {
		r.Header.Del(hostproto.AdmitHeader)
		// A worker that is restarting fails the dial and is answered busy,
		// so the request is the worker's once its connection is.
		r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { w.WriteHeader(http.StatusContinue) },
		}))
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &requestBody{ReadCloser: r.Body, rc: rc}
	}
	worker.proxy.ServeHTTP(w, r)
}

// requestBody is the agent's request body as the proxy reads it. A read
// may block on a client that stopped sending after the workload answered,
// and holds the server's body lock while it does; closing the body before
// its end sets a read deadline in the past, which ends that read, rather
// than wait for the lock.
type requestBody struct {
	io.ReadCloser
	rc     *http.ResponseController
	mu     sync.Mutex
	sawEOF bool
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.mu.Lock()
		b.sawEOF = true
		b.mu.Unlock()
	}
	return n, err
}

func (b *requestBody) Close() error {
	b.mu.Lock()
	ended := b.sawEOF
	b.mu.Unlock()
	if ended {
		return b.ReadCloser.Close()
	}
	_ = b.rc.SetReadDeadline(time.Now())
	return nil
}

type httpWorker struct {
	workers   *httpWorkers
	accepting bool
	inflight  int
	proxy     *httputil.ReverseProxy
	idle      chan struct{}
}

type httpWorkers struct {
	mu   sync.Mutex
	list []*httpWorker
	next uint64
}

func (w *httpWorkers) add() *httpWorker {
	h := &httpWorker{workers: w, idle: make(chan struct{}, 1)}
	w.mu.Lock()
	w.list = append(w.list, h)
	w.mu.Unlock()
	return h
}

// listener creates a runner's listening socket with a unique name, so a
// replacement never collides with a socket an exited runner's descendants
// still hold. The leading @ is Linux's abstract namespace: the socket lives
// as long as a descriptor does and needs no filesystem.
func (w *httpWorkers) listener() (*net.UnixListener, string, error) {
	w.mu.Lock()
	w.next++
	n := w.next
	w.mu.Unlock()
	addr := "@lazycloud-worker-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatUint(n, 10)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return nil, "", fmt.Errorf("listen for a worker: %w", err)
	}
	return listener, addr, nil
}

func (w *httpWorkers) acquire(concurrency int) *httpWorker {
	w.mu.Lock()
	defer w.mu.Unlock()
	var best *httpWorker
	for _, h := range w.list {
		if h.accepting && h.inflight < concurrency && (best == nil || h.inflight < best.inflight) {
			best = h
		}
	}
	if best != nil {
		best.inflight++
	}
	return best
}

func (h *httpWorker) open(addr string, concurrency int) {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		},
		MaxIdleConnsPerHost: concurrency,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	target := &url.URL{Scheme: "http", Host: "worker"}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			for _, name := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values := pr.In.Header.Values(name); len(values) > 0 {
					pr.Out.Header[name] = values
				}
			}
		},
		Transport:     transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del(BusyHeader)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var opErr *net.OpError
			if errors.As(err, &opErr) && opErr.Op == "dial" {
				w.Header().Set(BusyHeader, BusyFull)
				http.Error(w, "the worker is restarting", http.StatusServiceUnavailable)
				return
			}
			// The agent turns only a busy 503 into a refusal; this answer
			// reaches the caller as the workload's, so it is the API's Error.
			apitypes.WriteError(w, http.StatusBadGateway, apitypes.Unavailable, "the worker failed: "+err.Error())
		},
	}
	h.workers.mu.Lock()
	h.proxy, h.accepting = proxy, true
	h.workers.mu.Unlock()
}

func (h *httpWorker) stopAccepting() {
	h.workers.mu.Lock()
	h.accepting = false
	h.workers.mu.Unlock()
}

func (h *httpWorker) release() {
	h.workers.mu.Lock()
	h.inflight--
	idle := h.inflight == 0
	h.workers.mu.Unlock()
	if idle {
		select {
		case h.idle <- struct{}{}:
		default:
		}
	}
}

func (h *httpWorker) waitIdle(ctx context.Context, exited <-chan struct{}) {
	for {
		h.workers.mu.Lock()
		n := h.inflight
		h.workers.mu.Unlock()
		if n == 0 {
			return
		}
		select {
		case <-h.idle:
		case <-exited:
			return
		case <-ctx.Done():
			return
		}
	}
}
