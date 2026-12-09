package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	maxContainerAPICalls = 64
	maxContainerAPIBody  = 32 << 20
)

func (l *link) API(stream hostproto.ContainerLink_APIServer) error {
	select {
	case l.apiCalls <- struct{}{}:
		defer func() { <-l.apiCalls }()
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
	first.Head.ContainerId = l.container
	if len(first.GetBody()) > maxContainerAPIBody {
		return status.Error(codes.ResourceExhausted, "the request body is too large")
	}
	ctx, cancel := context.WithCancel(l.taskContext(stream.Context(), taskOf(first.GetHead())))
	defer cancel()
	up, err := l.payload.ContainerAPI(ctx)
	if err != nil {
		return fmt.Errorf("open container API call: %w", err)
	}
	if err := up.Send(first); err != nil {
		return fmt.Errorf("forward request head: %w", err)
	}
	l.goroutines.Go(func() {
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

type databaseNodeCall struct {
	cancelled <-chan struct{}
	returned  chan struct{}
}

// gRPC starts a caller's next call before the handler of the call it
// cancelled has returned, so a call that finds a cancelled one open waits
// for it to return. No directive is given before the container's network
// filter holds, so the engine, which waits for one, never runs without it.
func (l *link) DatabaseNode(ctx context.Context, report *hostproto.DatabaseNodeReport) (*hostproto.DatabaseNodeDirective, error) {
	select {
	case <-l.egressHeld:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	call := &databaseNodeCall{cancelled: ctx.Done(), returned: make(chan struct{})}
	for {
		l.mu.Lock()
		open := l.nodeCall
		if open == nil {
			l.nodeCall = call
		}
		l.mu.Unlock()
		if open == nil {
			break
		}
		select {
		case <-open.cancelled:
		default:
			return nil, status.Error(codes.ResourceExhausted, "the container already holds a database node call open")
		}
		select {
		case <-open.returned:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() {
		l.mu.Lock()
		l.nodeCall = nil
		l.mu.Unlock()
		close(call.returned)
	}()
	report.ContainerId = l.container
	return l.payload.DatabaseNode(ctx, report)
}

func taskOf(head *hostproto.APIRequestHead) string {
	for _, h := range head.GetHeaders() {
		if strings.EqualFold(h.GetName(), hostproto.TaskHeader) {
			return h.GetValue()
		}
	}
	return ""
}
