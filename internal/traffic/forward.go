package traffic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/metadata"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/serverlink"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
)

const (
	minIdleStreams     = 4
	maxDataStreams     = 4096
	maxStreamsPerEvent = 256
	inboundQueue       = 4
	topUpInterval      = 5 * time.Second
	closeWait          = 30 * time.Second
	admitsWait         = 5 * time.Second
)

// requests takes what the edge forwards to the host's containers.
type requests struct {
	p      *Program
	client hostproto.HostDataClient

	mu      sync.Mutex
	total   int
	streams sync.WaitGroup
}

type listening struct {
	idle  int
	ended bool
	// drained is closed once the Listen ended and no stream of it is idle.
	drained chan struct{}
	// abandoned ends closeWait after the Listen did, for an edge that is gone
	// without ending the streams it held idle.
	abandoned context.Context
}

func (l *listening) drainLocked() {
	if l.ended && l.idle == 0 {
		close(l.drained)
	}
}

// run takes requests until the program finishes, and returns once each has
// ended.
func (r *requests) run(ctx context.Context) {
	defer r.streams.Wait()
	listenCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.p.finishing, cancel) //nolint:contextcheck // The program finishes; its context goes on.
	defer stop()
	_ = serverlink.Reconnect(listenCtx, r.p.log, "data connection", nil, nil, func(listenCtx context.Context) error {
		return r.listen(ctx, listenCtx)
	})
}

func (r *requests) listen(ctx, listenCtx context.Context) error {
	listenCtx, cancel := context.WithCancel(listenCtx)
	defer cancel()
	id := uuid.NewString()
	events, err := r.client.Listen(listenCtx, &hostproto.ListenRequest{Admits: true, Id: id})
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if _, err := events.Header(); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	r.p.setListening(true)
	defer r.p.setListening(false)
	ctx = metadata.AppendToOutgoingContext(ctx, hostproto.ListenMetadata, id)
	abandoned, abandon := context.WithCancel(ctx)
	l := &listening{abandoned: abandoned, drained: make(chan struct{})}
	defer func() {
		r.mu.Lock()
		l.ended = true
		l.drainLocked()
		r.mu.Unlock()
		r.streams.Go(func() {
			defer abandon()
			timer := time.NewTimer(closeWait)
			defer timer.Stop()
			select {
			case <-l.drained:
			case <-timer.C:
			case <-ctx.Done():
			}
		})
	}()
	received := make(chan *hostproto.ListenEvent)
	failed := make(chan error, 1)
	r.streams.Go(func() { hostproto.Pump(listenCtx, events.Recv, received, failed) })
	r.fill(ctx, l, minIdleStreams)
	ticker := time.NewTicker(topUpInterval)
	defer ticker.Stop()
	for {
		select {
		case <-listenCtx.Done():
			return fmt.Errorf("listen: %w", listenCtx.Err())
		case err := <-failed:
			return fmt.Errorf("receive: %w", err)
		case event := <-received:
			r.fill(ctx, l, min(int(event.GetStreams()), maxStreamsPerEvent))
		case <-ticker.C:
			r.fill(ctx, l, minIdleStreams)
		}
	}
}

func (r *requests) fill(ctx context.Context, l *listening, n int) {
	r.mu.Lock()
	missing := n - l.idle
	r.mu.Unlock()
	r.open(ctx, l, missing)
}

func (r *requests) open(ctx context.Context, l *listening, n int) {
	for range n {
		r.mu.Lock()
		if r.total >= maxDataStreams {
			r.mu.Unlock()
			return
		}
		r.total++
		l.idle++
		r.mu.Unlock()
		r.streams.Go(func() { r.forward(ctx, l) })
	}
}

type forwardStream = hostproto.HostData_ForwardClient

func (r *requests) forward(ctx context.Context, l *listening) {
	assigned := false
	defer func() {
		r.mu.Lock()
		r.total--
		if !assigned {
			l.idle--
			l.drainLocked()
		}
		r.mu.Unlock()
	}()
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	keep := context.AfterFunc(l.abandoned, cancel) //nolint:contextcheck // Only an idle stream ends with its Listen.
	defer keep()
	stream, err := r.client.Forward(streamCtx)
	if err != nil {
		return
	}
	first, err := stream.Recv()
	if err != nil {
		return
	}
	keep()
	assigned = true
	r.mu.Lock()
	l.idle--
	l.drainLocked()
	refill := !l.ended && l.idle < minIdleStreams
	r.mu.Unlock()
	if refill {
		r.open(ctx, l, 1)
	}
	requestCtx, cancelRequest := context.WithCancel(streamCtx)
	defer cancelRequest()
	in := receive(stream, &r.streams, cancelRequest)
	r.serve(requestCtx, stream, in, first.GetHead())
	_ = stream.CloseSend()
	in.stop()
	timer := time.NewTimer(closeWait)
	defer timer.Stop()
	select {
	case <-in.ended:
	case <-timer.C:
		cancel()
		<-in.ended
	}
}

func (r *requests) serve(ctx context.Context, stream forwardStream, in *inbound, head *hostproto.RequestHead) {
	refuse := func(kind hostproto.ForwardErrorKind, message string) {
		_ = stream.Send(hostproto.ForwardRefusal(kind, message))
	}
	c := r.p.lookup(head.GetContainerId())
	if c == nil {
		refuse(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the container does not run on this host")
		return
	}
	switch kind := head.GetKind().(type) {
	case *hostproto.RequestHead_Http:
		mode := toWorkload
		if head.GetHeld() {
			admits, known := r.p.admits(ctx, c)
			switch {
			case !known:
				refuse(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the container's supervisor has not linked to this host")
				return
			case admits:
				mode = toWorkloadOnceAdmitted
			case stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_Admitted{Admitted: &hostproto.Admitted{}}}) != nil:
				return
			}
		}
		forwardHTTP(ctx, stream, in, c.requests, "http://container", kind.Http, mode)
		r.p.served(c)
	case *hostproto.RequestHead_Control:
		forwardHTTP(ctx, stream, in, c.control, "http://container", kind.Control, toSocket)
	case *hostproto.RequestHead_Port:
		port := kind.Port.GetPort()
		if port < 1 || port > 65535 {
			refuse(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, fmt.Sprintf("port %d is not a TCP port", port))
			return
		}
		forwardHTTP(ctx, stream, in, c.ports, "http://127.0.0.1:"+strconv.Itoa(int(port)), kind.Port.GetHttp(), toSocket)
		r.p.served(c)
	default:
		refuse(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, "the first message must be a request head")
	}
}

type forwardMode int

const (
	toSocket forwardMode = iota
	toWorkload
	toWorkloadOnceAdmitted
)

func (m forwardMode) refusesBusy() bool { return m != toSocket }

func forwardHTTP(ctx context.Context, stream forwardStream, in *inbound, transport http.RoundTripper, origin string, head *hostproto.HttpRequest, mode forwardMode) {
	req, err := http.NewRequestWithContext(ctx, head.GetMethod(), origin+head.GetUri(), in)
	if err != nil {
		_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, "invalid request: "+err.Error()))
		return
	}
	req.Host = head.GetHost()
	hostproto.HeadersIn(req.Header, head.GetHeaders())
	req.ContentLength = -1
	if length := req.Header.Get("Content-Length"); length != "" {
		if n, err := strconv.ParseInt(length, 10, 64); err == nil && n >= 0 {
			req.ContentLength = n
		}
	}
	upgrade := req.Header.Get("Upgrade") != ""
	if req.ContentLength == 0 || upgrade {
		hostproto.WithoutBody(req)
	}
	// An upgraded response's body does not half-close; its connection does.
	var dialed net.Conn
	trace := &httptrace.ClientTrace{GotConn: func(got httptrace.GotConnInfo) { dialed = got.Conn }}
	if mode == toWorkloadOnceAdmitted {
		req.Header.Set(hostproto.AdmitHeader, "1")
		admitted := false
		trace.Got1xxResponse = func(code int, _ textproto.MIMEHeader) error {
			if code == http.StatusContinue && !admitted {
				admitted = true
				_ = stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_Admitted{Admitted: &hostproto.Admitted{}}})
			}
			return nil
		}
	}
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
	resp, err := transport.RoundTrip(req)
	if err != nil {
		kind := hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			kind = hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING
		}
		_ = stream.Send(hostproto.ForwardRefusal(kind, "forward to the container: "+err.Error()))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if reason := resp.Header.Get(supervisor.BusyHeader); mode.refusesBusy() && resp.StatusCode == http.StatusServiceUnavailable && reason != "" {
		_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_BUSY, reason))
		return
	}
	if err := stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{
		Status: arith.ClampInt32(resp.StatusCode), Headers: hostproto.HeadersOut(resp.Header),
	}}}); err != nil {
		return
	}
	var tunnel sync.WaitGroup
	if conn, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
		tunnel.Go(func() {
			_, err := io.Copy(conn, in)
			if half, ok := dialed.(interface{ CloseWrite() error }); ok && err == nil && half.CloseWrite() == nil {
				select {
				case <-in.stopped:
					return
				case <-in.ended:
				}
			}
			_ = conn.Close()
		})
	}
	err = sendBody(stream, resp.Body)
	in.stop()
	tunnel.Wait()
	if err == nil {
		_ = stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}})
	}
}

func sendBody(stream forwardStream, r io.Reader) error {
	return hostproto.SendChunks(r, hostproto.ForwardChunk, func(chunk []byte) error {
		if err := stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_Data{Data: chunk}}); err != nil {
			return fmt.Errorf("send body: %w", err)
		}
		return nil
	})
}

type inbound struct {
	messages chan *hostproto.ForwardDown
	abort    func()
	failed   error
	stopped  chan struct{}
	stopper  sync.Once
	ended    chan struct{}

	pending []byte
	done    bool
}

func receive(stream forwardStream, owner *sync.WaitGroup, abort func()) *inbound {
	in := &inbound{
		abort:    abort,
		messages: make(chan *hostproto.ForwardDown, inboundQueue),
		stopped:  make(chan struct{}),
		ended:    make(chan struct{}),
	}
	owner.Go(func() { in.run(stream) })
	return in
}

func (in *inbound) run(stream forwardStream) {
	defer close(in.ended)
	defer close(in.messages)
	for {
		msg, err := stream.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				in.failed = err
				in.abort()
			}
			return
		}
		select {
		case in.messages <- msg:
		case <-in.stopped:
		}
	}
}

func (in *inbound) stop() {
	in.stopper.Do(func() { close(in.stopped) })
}

func (in *inbound) Read(p []byte) (int, error) {
	for len(in.pending) == 0 {
		if in.done {
			return 0, io.EOF
		}
		var msg *hostproto.ForwardDown
		var ok bool
		select {
		case msg, ok = <-in.messages:
		case <-in.stopped:
			return 0, io.EOF
		}
		if !ok {
			if in.failed != nil {
				return 0, fmt.Errorf("receive body: %w", in.failed)
			}
			return 0, io.ErrUnexpectedEOF
		}
		switch body := msg.GetBody().(type) {
		case *hostproto.ForwardDown_Data:
			in.pending = body.Data
		case *hostproto.ForwardDown_End:
			in.done = true
		default:
			return 0, errors.New("unexpected message in a request body")
		}
	}
	n := copy(p, in.pending)
	in.pending = in.pending[n:]
	return n, nil
}

func (in *inbound) Close() error { return nil }
