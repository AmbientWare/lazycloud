package traffic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
)

const (
	maxContainerAPICalls = 64
	maxContainerAPIBody  = 32 << 20
)

// APIRelay carries one container's API calls to the server, each under the
// container's id.
type APIRelay struct {
	container string
	server    hostproto.HostServiceClient
	trace     func(ctx context.Context, task string) context.Context
	calls     chan struct{}
	senders   sync.WaitGroup
}

// NewAPIRelay relays container's calls to server. trace puts a call in the
// trace of the task that makes it, which is empty outside a task.
func NewAPIRelay(container string, server hostproto.HostServiceClient, trace func(ctx context.Context, task string) context.Context) *APIRelay {
	return &APIRelay{container: container, server: server, trace: trace, calls: make(chan struct{}, maxContainerAPICalls)}
}

// Wait returns once every call that has ended left nothing behind.
func (r *APIRelay) Wait() { r.senders.Wait() }

// API carries one call, whose server stream it is.
func (r *APIRelay) API(stream grpc.BidiStreamingServer[hostproto.APIRequest, hostproto.APIResponse]) error {
	select {
	case r.calls <- struct{}{}:
		defer func() { <-r.calls }()
	default:
		return status.Errorf(codes.ResourceExhausted, "more than %d container API calls are in flight", maxContainerAPICalls)
	}
	first, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("receive request head: %w", err)
	}
	if first.GetHead() == nil {
		return status.Error(codes.InvalidArgument, "the first message must carry the request head")
	}
	first.Head.ContainerId = r.container
	if len(first.GetBody()) > maxContainerAPIBody {
		return status.Error(codes.ResourceExhausted, "the request body is too large")
	}
	ctx, cancel := context.WithCancel(r.trace(stream.Context(), taskOf(first.GetHead())))
	defer cancel()
	up, err := r.server.ContainerAPI(ctx)
	if err != nil {
		return fmt.Errorf("open container API call: %w", err)
	}
	if err := up.Send(first); err != nil {
		return fmt.Errorf("forward request head: %w", err)
	}
	r.senders.Go(func() {
		total := len(first.GetBody())
		for {
			msg, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = up.CloseSend()
				}
				return
			}
			total += len(msg.GetBody())
			if msg.GetHead() != nil || total > maxContainerAPIBody {
				cancel()
				return
			}
			if up.Send(msg) != nil {
				return
			}
		}
	})
	for {
		msg, err := up.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(msg); err != nil {
			return fmt.Errorf("forward response: %w", err)
		}
	}
}

func taskOf(head *hostproto.APIRequestHead) string {
	for _, h := range head.GetHeaders() {
		if strings.EqualFold(h.GetName(), hostproto.TaskHeader) {
			return h.GetValue()
		}
	}
	return ""
}

// containerServer serves ContainerTraffic to one container.
type containerServer struct {
	hostproto.UnimplementedContainerTrafficServer
	relay  *APIRelay
	server *grpc.Server
	done   chan struct{}
}

// API implements ContainerTraffic.
func (s *containerServer) API(stream grpc.BidiStreamingServer[hostproto.APIRequest, hostproto.APIResponse]) error {
	return s.relay.API(stream)
}

func (p *Program) serveContainer(ctx context.Context, c *container) (*containerServer, error) {
	listener, err := ListenInLinkDir(ctx, c.dir, APISocket, c.database)
	if err != nil {
		return nil, err
	}
	s := &containerServer{
		relay: NewAPIRelay(c.id, p.server, func(ctx context.Context, task string) context.Context { return p.taskContext(ctx, c, task) }),
		server: grpc.NewServer(
			grpc.WaitForHandlers(true),
			grpc.MaxRecvMsgSize(supervisor.MaxMessageBytes),
			grpc.MaxSendMsgSize(supervisor.MaxMessageBytes),
		),
		done: make(chan struct{}),
	}
	hostproto.RegisterContainerTrafficServer(s.server, s)
	p.work.Go(func() {
		defer close(s.done)
		_ = s.server.Serve(listener)
	})
	return s, nil
}

func (s *containerServer) stop() {
	s.server.Stop()
	s.ended()
}

// finish takes no further call and waits for those it has.
func (s *containerServer) finish() {
	s.server.GracefulStop()
	s.ended()
}

func (s *containerServer) ended() {
	<-s.done
	s.relay.Wait()
}
