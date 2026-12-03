package agent

import (
	"context"
	"errors"
	"log/slog"
	"net"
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
	case <-time.After(15 * time.Second):
		t.Fatal("outcome was not delivered after the outage")
	}
	c.completions.Wait()
	if running := c.snapshot().GetRunningAttempts(); len(running) != 0 {
		t.Fatalf("running attempts once the outcome was recorded %v", running)
	}
}

func TestOutcomeCallsEndWithTheirBound(t *testing.T) {
	t.Parallel()
	calls := 0
	deliver := func(ctx, until context.Context) (context.Context, chan struct{}) {
		calling, delivered := make(chan context.Context), make(chan struct{})
		go func() {
			defer close(delivered)
			deliverOutcome(ctx, until, slog.New(slog.DiscardHandler), "task", time.Hour, func(ctx context.Context) error {
				if calls++; calls == 1 {
					calling <- ctx
				}
				<-ctx.Done()
				return status.Error(codes.Unavailable, ctx.Err().Error())
			})
		}()
		return <-calling, delivered
	}
	ended := func(delivered chan struct{}, what string) {
		t.Helper()
		select {
		case <-delivered:
		case <-time.After(5 * time.Second):
			t.Fatalf("the outcome call outlived %s", what)
		}
	}

	stopped, stop := context.WithCancel(t.Context())
	drain, endDrain := context.WithCancel(t.Context())
	call, delivered := deliver(stopped, drain)
	stop()
	if call.Err() != nil {
		t.Fatal("the agent's stop cut the outcome call in flight")
	}
	endDrain()
	ended(delivered, "the drain")

	calls = 0
	window, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, delivered = deliver(window, window)
	ended(delivered, "its window")
	if calls != 1 {
		t.Fatalf("an outcome made %d calls in a window one call outlasted", calls)
	}
}

func TestContainerAcceptsOneOutcomePerRunningAttempt(t *testing.T) {
	t.Parallel()
	server := newHostServer()
	c := newTestContainer(t, server)
	attempt := uuid.NewString()
	c.setRunning(attempt)

	c.onFinished(succeeded(uuid.NewString()))
	c.onFinished(succeeded(attempt))
	c.onFinished(succeeded(attempt))
	select {
	case r := <-server.completions:
		if r.GetAttemptId() != attempt {
			t.Fatalf("completion %v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no completion")
	}
	c.onFinished(succeeded(attempt))
	c.completions.Wait()
	select {
	case r := <-server.completions:
		t.Fatalf("unexpected completion %v", r)
	default:
	}
	if running := c.snapshot().GetRunningAttempts(); len(running) != 0 {
		t.Fatalf("running attempts %v", running)
	}
}

func TestLinkDeliversEveryCommandAcrossReconnects(t *testing.T) {
	t.Parallel()
	// No more than the queue holds, so a slow reader never has one dropped.
	const commands, reconnects = maxLinkQueue, 40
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

	var mu sync.Mutex
	received := map[string]bool{}
	var readers sync.WaitGroup
	connect := func(ctx context.Context) {
		stream, err := client.Connect(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		readers.Go(func() {
			for {
				command, err := stream.Recv()
				if err != nil {
					return
				}
				if run := command.GetRun(); run != nil {
					mu.Lock()
					received[run.GetAttemptId()] = true
					mu.Unlock()
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		cancel()
		readers.Wait()
	}()
	enqueued := make(chan struct{})
	go func() {
		defer close(enqueued)
		for i := range commands {
			l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Run{Run: &hostproto.RunAttempt{AttemptId: uuid.NewString()}}})
			if i%50 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}()
	for range reconnects {
		connect(ctx)
		time.Sleep(time.Millisecond)
	}
	<-enqueued
	testkit.Eventually(t, "the supervisor receives every command", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(received) == commands
	})
}

func TestLinkClosedBeforeServingReleasesItsListener(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t, newHostServer())
	l, err := listenLink(t.Context(), c, c.linkDir())
	if err != nil {
		t.Fatal(err)
	}
	l.close(0)
	accepted := make(chan error, 1)
	go func() {
		conn, err := l.listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
		accepted <- err
	}()
	select {
	case err := <-accepted:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("accept on a closed link: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = l.listener.Close()
		t.Fatal("the listener is still open")
	}
}
