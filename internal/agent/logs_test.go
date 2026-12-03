package agent

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

type gatedLogs struct {
	hostproto.HostServiceClient
	gate chan struct{}

	mu    sync.Mutex
	taken []string
}

func (g *gatedLogs) AppendLogs(ctx context.Context, r *hostproto.AppendLogsRequest, _ ...grpc.CallOption) (*hostproto.AppendLogsResponse, error) {
	select {
	case <-g.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, line := range r.GetLines() {
		g.taken = append(g.taken, line.GetData())
	}
	return &hostproto.AppendLogsResponse{}, nil
}

func TestAgentAppliesLogBackpressure(t *testing.T) {
	t.Parallel()
	const lines, lineBytes = 8192, 1023
	synctest.Test(t, func(t *testing.T) {
		server := &gatedLogs{gate: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		dir := t.TempDir()
		a := &Agent{
			cfg:     Config{StateDir: dir, SocketDir: filepath.Join(dir, "s")},
			log:     slog.New(slog.DiscardHandler),
			payload: server,
			ctx:     ctx,
		}
		defer a.work.Wait()
		defer cancel()
		c := a.newContainer("container", "app:handle", 1, nil, hostproto.ContainerPhase_CONTAINER_PHASE_READY)

		var taken atomic.Int64
		all := make(chan struct{})
		a.work.Go(func() {
			defer close(all)
			for i := range lines {
				c.onSupervisorMessage(ctx, &hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Output{Output: &hostproto.OutputChunk{
					Data: fmt.Sprintf("%08d", i) + strings.Repeat("x", lineBytes-8),
				}}})
				taken.Add(1)
			}
		})

		synctest.Wait()
		if held := taken.Load() * lineBytes; held > logBufferBytes+lineBytes {
			t.Fatalf("the agent holds %d bytes of output its server has not taken, over its buffer of %d", held, logBufferBytes)
		}
		close(server.gate)
		<-all
		c.logs.waitFlushed(ctx, c.logs.mark())
		server.mu.Lock()
		defer server.mu.Unlock()
		if len(server.taken) != lines {
			t.Fatalf("got %d of %d lines", len(server.taken), lines)
		}
		for i, line := range server.taken {
			if !strings.HasPrefix(line, fmt.Sprintf("%08d", i)) || len(line) != lineBytes {
				t.Fatalf("line %d is %.20q (%d bytes)", i, line, len(line))
			}
		}
	})
}
