package agent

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

	"github.com/AmbientWare/lazycloud/internal/hostproto"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
)

const (
	minIdleStreams     = 4
	maxDataStreams     = 4096
	maxStreamsPerEvent = 256
	inboundQueue       = 4
	topUpInterval      = 5 * time.Second
	closeWait          = 30 * time.Second
)

type dataLink struct {
	a      *Agent
	client hostproto.HostDataClient

	mu       sync.Mutex
	total    int
	inFlight int
	closed   bool
	quiet    chan struct{}
	streams  sync.WaitGroup
}

type listening struct {
	idle  int
	ended bool
}

// admit counts a request in flight unless the link is closed.
func (d *dataLink) admit() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	d.inFlight++
	return true
}

func (d *dataLink) done() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inFlight--
	if d.inFlight == 0 {
		select {
		case d.quiet <- struct{}{}:
		default:
		}
	}
}

// closeWhenIdle refuses every request from the moment none is in flight, or
// once ctx ends, so a restart drops no request the agent took.
func (d *dataLink) closeWhenIdle(ctx context.Context) {
	for {
		d.mu.Lock()
		if d.inFlight == 0 || ctx.Err() != nil {
			d.closed = true
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		select {
		case <-d.quiet:
		case <-ctx.Done():
		}
	}
}

func (d *dataLink) run(ctx context.Context) {
	defer d.streams.Wait()
	_ = d.a.reconnect(ctx, "data connection", nil, d.listen)
}

func (d *dataLink) listen(ctx context.Context) error {
	l := &listening{}
	defer func() {
		d.mu.Lock()
		l.ended = true
		d.mu.Unlock()
	}()
	listenCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events, err := d.client.Listen(listenCtx, &hostproto.ListenRequest{Admits: true})
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	received := make(chan *hostproto.ListenEvent)
	failed := make(chan error, 1)
	d.streams.Go(func() { hostproto.Pump(listenCtx, events.Recv, received, failed) })
	d.topUp(ctx, l)
	ticker := time.NewTicker(topUpInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("listen: %w", ctx.Err())
		case err := <-failed:
			return fmt.Errorf("receive: %w", err)
		case event := <-received:
			d.fill(ctx, l, min(int(event.GetStreams()), maxStreamsPerEvent))
		case <-ticker.C:
			d.topUp(ctx, l)
		}
	}
}

func (d *dataLink) topUp(ctx context.Context, l *listening) { d.fill(ctx, l, minIdleStreams) }

func (d *dataLink) fill(ctx context.Context, l *listening, n int) {
	d.mu.Lock()
	missing := n - l.idle
	d.mu.Unlock()
	d.open(ctx, l, missing)
}

func (d *dataLink) open(ctx context.Context, l *listening, n int) {
	for range n {
		d.mu.Lock()
		if d.total >= maxDataStreams {
			d.mu.Unlock()
			return
		}
		d.total++
		l.idle++
		d.mu.Unlock()
		d.streams.Go(func() { d.forward(ctx, l) })
	}
}

type forwardStream = hostproto.HostData_ForwardClient

func (d *dataLink) forward(ctx context.Context, l *listening) {
	assigned := false
	defer func() {
		d.mu.Lock()
		d.total--
		if !assigned {
			l.idle--
		}
		d.mu.Unlock()
	}()
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := d.client.Forward(streamCtx)
	if err != nil {
		return
	}
	first, err := stream.Recv()
	if err != nil {
		return
	}
	assigned = true
	d.mu.Lock()
	l.idle--
	refill := !l.ended && l.idle < minIdleStreams
	d.mu.Unlock()
	if refill {
		d.open(ctx, l, 1)
	}
	requestCtx, cancelRequest := context.WithCancel(streamCtx)
	defer cancelRequest()
	in := receive(stream, &d.streams, cancelRequest)
	if d.admit() {
		// In flight until the server ends the stream: what serve sent may not
		// have left the agent before that.
		defer d.done()
		d.serve(requestCtx, stream, in, first.GetHead())
	} else {
		_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the agent is restarting"))
	}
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

func (d *dataLink) serve(ctx context.Context, stream forwardStream, in *inbound, head *hostproto.RequestHead) {
	c := d.a.lookup(head.GetContainerId())
	switch kind := head.GetKind().(type) {
	case *hostproto.RequestHead_Http:
		var serves, admits bool
		if c != nil {
			serves, admits = c.servesHTTP()
		}
		if !serves {
			_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the container does not serve HTTP on this host"))
			break
		}
		held := head.GetHeld()
		if held && !admits {
			held = false
			if stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_Admitted{Admitted: &hostproto.Admitted{}}}) != nil {
				break
			}
		}
		mode := toWorkload
		if held {
			mode = toWorkloadOnceAdmitted
		}
		forwardHTTP(ctx, stream, in, c.requests, "http://container", kind.Http, mode)
		c.served()
	case *hostproto.RequestHead_Control:
		if c == nil || !c.reachable() {
			_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the container does not run on this host"))
			break
		}
		forwardHTTP(ctx, stream, in, c.control, "http://container", kind.Control, toSocket)
	case *hostproto.RequestHead_Port:
		port := kind.Port.GetPort()
		if port < 1 || port > 65535 {
			_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, fmt.Sprintf("port %d is not a TCP port", port)))
			break
		}
		if c == nil || !c.reachable() {
			_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the container does not run on this host"))
			break
		}
		forwardHTTP(ctx, stream, in, c.ports, "http://127.0.0.1:"+strconv.Itoa(int(port)), kind.Port.GetHttp(), toSocket)
		c.served()
	default:
		_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, "the first message must be a request head"))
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
