package agent

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

type databaseNodeCall struct {
	cancelled <-chan struct{}
	returned  chan struct{}
}

// gRPC starts a caller's next call before the handler of the call it
// cancelled has returned, so a call that finds a cancelled one open waits
// for it to return.
func (l *link) DatabaseNode(ctx context.Context, report *hostproto.DatabaseNodeReport) (*hostproto.DatabaseNodeDirective, error) {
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
	report.VolumeUsedBytes, report.VolumeTotalBytes = l.volumeUsage()
	return l.payload.DatabaseNode(ctx, report)
}
