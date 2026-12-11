package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// ErrContainerUnreachable means nothing reached the container: its host has
// no data connection here, or the agent does not run it.
var ErrContainerUnreachable = errors.New("the container cannot be reached")

// reach is exchange for a request that is sent to its container once and
// has no deadline: a refusal is its error.
func (e *Edge) reach(ctx context.Context, host uuid.UUID, head *hostproto.RequestHead, rc *http.ResponseController, body *requestBody) (*exchangeState, error) {
	ex, err := e.exchange(ctx, host, head, rc, body, time.Time{})
	if err != nil {
		return nil, err
	}
	refusal := ex.first.GetError()
	if refusal == nil {
		return ex, nil
	}
	left := ex.close()
	if refusal.GetKind() == hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING {
		return nil, fmt.Errorf("%w: %s", ErrContainerUnreachable, refusal.GetMessage())
	}
	return nil, hostFailed(left, fmt.Errorf("the container failed the request: %s", refusal.GetMessage()))
}

// call sends req to the control API of the container on host and returns
// the exchange once the container answered. An upgrade request sends no
// body.
func (e *Edge) call(ctx context.Context, host, container uuid.UUID, req *http.Request, rc *http.ResponseController) (*exchangeState, error) {
	body := &requestBody{
		upgrade: strings.EqualFold(req.Header.Get("Connection"), "upgrade") || req.Header.Get("Upgrade") != "",
		release: func() {},
	}
	header := req.Header.Clone()
	for name := range header {
		if hostproto.IsHopHeader(name) && (!body.upgrade || (name != "Connection" && name != "Upgrade")) {
			header.Del(name)
		}
	}
	header.Del("Content-Length")
	if !body.upgrade && req.Body != nil && req.Body != http.NoBody {
		body.stream = req.Body
		if req.ContentLength > 0 {
			header.Set("Content-Length", fmt.Sprint(req.ContentLength))
		}
	}
	ex, err := e.reach(ctx, host, &hostproto.RequestHead{ContainerId: container.String(), Kind: &hostproto.RequestHead_Control{Control: &hostproto.HttpRequest{
		Method: req.Method, Uri: req.URL.RequestURI(), Host: req.Host, Headers: hostproto.HeadersOut(header),
	}}}, rc, body)
	if errors.Is(err, errNoStream) {
		return nil, fmt.Errorf("%w: %w", ErrContainerUnreachable, err)
	}
	return ex, err
}

// Relay sends call to the control API of the container on host and answers
// r with what the container answers, of whose headers the caller is sent
// those named. call's body does not read r's connection: nothing here ends
// such a read when the answer comes first. An error means w was written
// nothing.
func (e *Edge) Relay(w http.ResponseWriter, r *http.Request, host, container uuid.UUID, call *http.Request, headers ...string) error {
	ex, err := e.call(r.Context(), host, container, call, http.NewResponseController(w))
	if err != nil {
		return err
	}
	head := ex.first.GetHead()
	head.Headers = slices.DeleteFunc(head.GetHeaders(), func(h *hostproto.Header) bool {
		return !slices.Contains(headers, http.CanonicalHeaderKey(h.GetName()))
	})
	e.respond(w, r, ex)
	return nil
}

// RoundTrip sends req to the control API of the container on host and
// returns its response, whose body streams back; closing it ends the
// exchange. After a 101 the response body is the tunnel.
func (e *Edge) RoundTrip(ctx context.Context, host, container uuid.UUID, req *http.Request) (*http.Response, error) {
	ex, err := e.call(ctx, host, container, req, nil)
	if err != nil {
		return nil, err
	}
	h := ex.first.GetHead()
	resp := &http.Response{
		StatusCode: int(h.GetStatus()), Status: fmt.Sprintf("%d %s", h.GetStatus(), http.StatusText(int(h.GetStatus()))),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Request: req, ContentLength: -1,
	}
	hostproto.HeadersIn(resp.Header, h.GetHeaders())
	resp.Body = &containerBody{ex: ex, tunnel: resp.StatusCode == http.StatusSwitchingProtocols}
	return resp, nil
}

type containerBody struct {
	ex     *exchangeState
	tunnel bool

	pending []byte
	done    bool

	writeMu sync.Mutex
	closed  sync.Once
}

func (b *containerBody) Read(out []byte) (int, error) {
	for len(b.pending) == 0 {
		if b.done {
			return 0, io.EOF
		}
		msg, err := b.ex.stream.stream.Recv()
		if err != nil {
			b.done = true
			if errors.Is(err, io.EOF) {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, fmt.Errorf("receive body: %w", err)
		}
		switch body := msg.GetBody().(type) {
		case *hostproto.ForwardUp_Data:
			b.pending = body.Data
		case *hostproto.ForwardUp_End:
			b.done = true
		case *hostproto.ForwardUp_Error:
			b.done = true
			return 0, fmt.Errorf("the container failed the response: %s", body.Error.GetMessage())
		default:
			b.done = true
			return 0, errors.New("unexpected message in a response body")
		}
	}
	n := copy(out, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *containerBody) Write(data []byte) (int, error) {
	if !b.tunnel {
		return 0, errors.New("only an upgraded exchange takes writes")
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	return b.ex.stream.sendData(data)
}

func (b *containerBody) CloseWrite() error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if err := b.ex.stream.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}}); err != nil {
		return fmt.Errorf("send end: %w", err)
	}
	return nil
}

func (b *containerBody) Close() error {
	b.closed.Do(func() { b.ex.close() })
	return nil
}
