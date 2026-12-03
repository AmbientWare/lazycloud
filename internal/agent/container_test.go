package agent

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func newTestAgent(t *testing.T, server *hostServer) (*Agent, *grpc.ClientConn) {
	t.Helper()
	grpcServer, address := server.serve(t, "127.0.0.1:0")
	conn, err := dialServer(Config{Server: address, ServerPlaintext: true}, server.hostToken)
	if err != nil {
		t.Fatal(err)
	}
	dir := testkit.ShortDir(t)
	layers, _ := testLayerSources(t)
	ctx, cancel := context.WithCancel(context.Background())
	a := &Agent{
		cfg:        Config{StateDir: dir, SocketDir: filepath.Join(dir, "s")},
		log:        slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})),
		payload:    hostproto.NewHostServiceClient(conn),
		http:       http.DefaultClient,
		layers:     layers,
		ctx:        ctx,
		drain:      ctx,
		containers: map[string]*container{},
	}
	t.Cleanup(func() {
		cancel()
		a.work.Wait()
		_ = conn.Close()
		grpcServer.Stop()
	})
	return a, conn
}

func newTestContainer(t *testing.T, server *hostServer) *container {
	t.Helper()
	a, _ := newTestAgent(t, server)
	return a.newContainer(uuid.NewString(), "app:handle", 1, nil, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
}

func succeeded(attempt string) *hostproto.AttemptFinished {
	return &hostproto.AttemptFinished{AttemptId: attempt, Outcome: &hostproto.AttemptFinished_Success{Success: &hostproto.TaskSuccess{
		Encoding: hostproto.PayloadEncoding_PAYLOAD_ENCODING_JSON, Result: []byte("1"),
	}}}
}

func (c *container) setRunning(attempts ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, attempt := range attempts {
		c.running[attempt] = struct{}{}
	}
}

func TestCompletionOutlastsAServerOutage(t *testing.T) {
	t.Parallel()
	server := newHostServer()
	c := newTestContainer(t, server)
	attempt := uuid.NewString()
	c.setRunning(attempt)
	refused := func() int {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.refusedCompletions
	}
	server.mu.Lock()
	server.completeOutage = true
	server.mu.Unlock()

	c.onFinished(succeeded(uuid.NewString()))
	c.onFinished(succeeded(attempt))
	c.onFinished(succeeded(attempt))
	testkit.Eventually(t, "the outcome is tried three times during the outage", func() bool { return refused() >= 3 })
	if running := c.snapshot().GetRunningAttempts(); !slices.Equal(running, []string{attempt}) {
		t.Fatalf("running attempts during the outage %v", running)
	}
	server.mu.Lock()
	server.completeOutage = false
	server.mu.Unlock()
	select {
	case r := <-server.completions:
		if r.GetAttemptId() != attempt {
			t.Fatalf("completion %v", r)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatal("outcome was not delivered after the outage")
	}
	c.completions.Wait()
	if running := c.snapshot().GetRunningAttempts(); len(running) != 0 {
		t.Fatalf("running attempts once the outcome was recorded %v", running)
	}
	c.onFinished(succeeded(attempt))
	c.completions.Wait()
	select {
	case r := <-server.completions:
		t.Fatalf("a second outcome for one attempt, or one for an attempt the container does not run: %v", r)
	default:
	}
}

func TestAnAgentStopDoesNotCutAnOutcomeCallInFlight(t *testing.T) {
	t.Parallel()
	stopped, stop := context.WithCancel(t.Context())
	drain, endDrain := context.WithCancel(t.Context())
	calling, delivered := make(chan context.Context), make(chan struct{})
	go func() {
		defer close(delivered)
		deliverOutcome(stopped, drain, slog.New(slog.DiscardHandler), "task", time.Hour, func(ctx context.Context) error {
			calling <- ctx
			<-ctx.Done()
			return status.Error(codes.Unavailable, ctx.Err().Error())
		})
	}()
	call := <-calling
	stop()
	if call.Err() != nil {
		t.Fatal("the agent's stop cut the outcome call in flight")
	}
	endDrain()
	select {
	case <-delivered:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the outcome call outlived the drain")
	}
}

func TestLinkDeliversEveryCommandAcrossReconnects(t *testing.T) {
	t.Parallel()
	// No more than the queue holds, so a slow reader never has one dropped.
	const reconnects, each = 32, maxLinkQueue / 32
	c := newTestContainer(t, newHostServer())
	l, err := listenLink(t.Context(), c, c.linkDir())
	if err != nil {
		t.Fatal(err)
	}
	c.link = l
	l.serve()
	t.Cleanup(func() { l.close(0) })
	conn, err := grpc.NewClient("unix:"+l.path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := hostproto.NewContainerLinkClient(conn)

	ctx, cancel := context.WithCancel(t.Context())
	var readers sync.WaitGroup
	defer func() {
		cancel()
		readers.Wait()
	}()
	runs := make(chan string)
	received := map[string]bool{}
	deadline := time.After(testkit.WaitLimit)
	receive := func(n int) {
		t.Helper()
		for len(received) < n {
			select {
			case attempt := <-runs:
				received[attempt] = true
			case <-deadline:
				t.Fatalf("the supervisor received %d of %d commands", len(received), n)
			}
		}
	}
	// Each stream is replaced while half of its commands are still queued or
	// on their way; a replaced stream is read to its end, as the supervisor
	// reads it.
	for round := range reconnects {
		stream, err := client.Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		readers.Go(func() {
			for {
				command, err := stream.Recv()
				if err != nil {
					return
				}
				if run := command.GetRun(); run != nil {
					select {
					case runs <- run.GetAttemptId():
					case <-ctx.Done():
						return
					}
				}
			}
		})
		for range each {
			l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Run{Run: &hostproto.RunAttempt{AttemptId: uuid.NewString()}}})
		}
		receive(round*each + each/2)
	}
	receive(reconnects * each)
}
