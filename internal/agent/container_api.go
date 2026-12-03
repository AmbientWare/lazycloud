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
	case l.c.apiCalls <- struct{}{}:
		defer func() { <-l.c.apiCalls }()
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
	first.Head.ContainerId = l.c.id
	if len(first.GetBody()) > maxContainerAPIBody {
		return status.Error(codes.ResourceExhausted, "the request body is too large")
	}
	ctx, cancel := context.WithCancel(l.c.taskContext(stream.Context(), taskOf(first.GetHead())))
	defer cancel()
	up, err := l.c.a.payload.ContainerAPI(ctx)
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
			return err //nolint:wrapcheck // The status passes through to the supervisor.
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
