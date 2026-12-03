package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// APISocketEnv names the container API socket inside the container. The
// SDK in the container sends its API calls there.
const APISocketEnv = "LAZYCLOUD_CONTAINER_API"

const (
	maxAPIBody  = 32 << 20
	maxAPICalls = 32

	anyUserSocketMode = 0o666
)

const identifiedBySocketNotCredential = "Authorization"

func dropUnforwardedHeaders(h http.Header) {
	hostproto.DropHopHeaders(h)
	h.Del(identifiedBySocketNotCredential)
}

func (s *Supervisor) serveAPI(ctx context.Context, path string, client hostproto.ContainerLinkClient) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale API socket: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("listen on API socket: %w", err)
	}
	if err := os.Chmod(path, anyUserSocketMode); err != nil {
		_ = listener.Close()
		return fmt.Errorf("chmod API socket: %w", err)
	}
	proxy := &apiProxy{client: client, calls: make(chan struct{}, maxAPICalls)}
	server := &http.Server{Handler: proxy, ReadHeaderTimeout: 10 * time.Second}
	stopped := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stopped()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve API socket: %w", err)
	}
	return nil
}

type apiProxy struct {
	client hostproto.ContainerLinkClient
	calls  chan struct{}
}

func (p *apiProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > maxAPIBody {
		apitypes.WriteError(w, http.StatusRequestEntityTooLarge, apitypes.PayloadTooLarge, "the request body exceeds 32 MiB")
		return
	}
	select {
	case p.calls <- struct{}{}:
		defer func() { <-p.calls }()
	case <-r.Context().Done():
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stream, err := p.client.API(ctx, grpc.WaitForReady(true))
	if err != nil {
		writeStatusError(w, err)
		return
	}
	dropUnforwardedHeaders(r.Header)
	head := &hostproto.APIRequestHead{Method: r.Method, Target: r.URL.RequestURI(), Headers: hostproto.HeadersOut(r.Header)}
	if err := sendBody(stream, head, http.MaxBytesReader(w, r.Body, maxAPIBody)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			apitypes.WriteError(w, http.StatusRequestEntityTooLarge, apitypes.PayloadTooLarge, "the request body exceeds 32 MiB")
			return
		}
		if _, recvErr := stream.Recv(); recvErr != nil {
			writeStatusError(w, recvErr)
			return
		}
		writeStatusError(w, err)
		return
	}
	first, err := stream.Recv()
	if err != nil {
		writeStatusError(w, err)
		return
	}
	hostproto.HeadersIn(w.Header(), first.GetHead().GetHeaders())
	dropUnforwardedHeaders(w.Header())
	w.WriteHeader(int(first.GetHead().GetStatus()))
	flush := http.NewResponseController(w)
	for msg := first; ; {
		if len(msg.GetBody()) > 0 {
			if _, err := w.Write(msg.GetBody()); err != nil {
				return
			}
			if err := flush.Flush(); err != nil {
				return
			}
		}
		if msg, err = stream.Recv(); err != nil {
			return
		}
	}
}

func sendBody(stream hostproto.ContainerLink_APIClient, head *hostproto.APIRequestHead, body io.Reader) error {
	msg := &hostproto.APIRequest{Head: head}
	send := func(chunk []byte) error {
		msg.Body = chunk
		if err := stream.Send(msg); err != nil {
			return fmt.Errorf("send request: %w", err)
		}
		msg = &hostproto.APIRequest{}
		return nil
	}
	if err := hostproto.SendChunks(body, hostproto.APIChunk, send); err != nil {
		return err
	}
	if msg.Head != nil {
		if err := send(nil); err != nil {
			return err
		}
	}
	if err := stream.CloseSend(); err != nil {
		return fmt.Errorf("close request: %w", err)
	}
	return nil
}

func writeStatusError(w http.ResponseWriter, err error) {
	st, _ := status.FromError(err)
	message := st.Message()
	switch st.Code() {
	case codes.PermissionDenied:
		apitypes.WriteError(w, http.StatusForbidden, apitypes.Forbidden, message)
	case codes.InvalidArgument:
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, message)
	case codes.Unauthenticated:
		apitypes.WriteError(w, http.StatusUnauthorized, apitypes.Unauthenticated, message)
	case codes.OK, codes.Canceled, codes.Unknown, codes.DeadlineExceeded, codes.NotFound, codes.AlreadyExists,
		codes.ResourceExhausted, codes.FailedPrecondition, codes.Aborted, codes.OutOfRange, codes.Unimplemented,
		codes.Internal, codes.Unavailable, codes.DataLoss:
		apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Internal, "container API unavailable: "+message)
	}
}
