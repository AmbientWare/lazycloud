package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	containertypes "github.com/moby/moby/api/types/container"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/serverlink"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func dialHost(t *testing.T, server *hostServer) *grpc.ClientConn {
	t.Helper()
	grpcServer, address := server.serve(t, "127.0.0.1:0")
	conn, err := serverlink.Server{Address: address, Plaintext: true}.Dial(server.hostToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		grpcServer.Stop()
	})
	return conn
}

func newTestAgent(t *testing.T, server *hostServer, logs io.Writer) (*Agent, *grpc.ClientConn) {
	t.Helper()
	conn := dialHost(t, server)
	dir := testkit.ShortDir(t)
	layers, _ := testLayerSources(t)
	ctx, cancel := context.WithCancel(context.Background())
	a := &Agent{
		cfg:        Config{StateDir: dir, SocketDir: filepath.Join(dir, "s")},
		log:        slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		payload:    hostproto.NewHostServiceClient(conn),
		http:       http.DefaultClient,
		sources:    &sourceCache{dir: dir, http: http.DefaultClient},
		layers:     layers,
		ctx:        ctx,
		drain:      ctx,
		containers: map[string]*container{},
	}
	a.traffic = newTrafficLink(a)
	var err error
	if a.pods, err = newPodEndpoint(a); err != nil {
		t.Fatal(err)
	}
	a.goOwned(a.pods.reconcile)
	t.Cleanup(func() {
		cancel()
		a.work.Wait()
	})
	return a, conn
}

func newTestContainer(t *testing.T, server *hostServer) *container {
	t.Helper()
	a, _ := newTestAgent(t, server, os.Stderr)
	c := a.newContainer(uuid.NewString(), "app:handle", 1, nil, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	l, err := c.listenLink(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c.link = l
	t.Cleanup(func() { l.close(0) })
	return c
}

func succeeded(attempt string) *hostproto.AttemptFinished {
	return &hostproto.AttemptFinished{AttemptId: attempt, Outcome: &hostproto.AttemptFinished_Success{Success: &hostproto.TaskSuccess{
		Result: []byte("1"),
	}}}
}

func TestCompletionOutlastsAServerOutage(t *testing.T) {
	t.Parallel()
	server := newHostServer()
	view := server.view
	c := newTestContainer(t, server)
	attempt := uuid.NewString()
	c.dispatch(&hostproto.ClaimedTask{TaskId: uuid.NewString(), AttemptId: attempt})

	server.refuseOutcomes(true)
	c.onFinished(succeeded(uuid.NewString()))
	c.onFinished(succeeded(attempt))
	c.onFinished(succeeded(attempt))
	view.await(t, "the outcome tried three times during the outage", func() bool { return view.refusedCompletions >= 3 })
	if running := c.snapshot().GetRunningAttempts(); !slices.Equal(running, []string{attempt}) {
		t.Fatalf("running attempts during the outage %v", running)
	}
	server.refuseOutcomes(false)
	view.await(t, "the outcome of attempt "+attempt, func() bool { return view.completions[attempt] != nil })
	c.completions.Wait()
	if running := c.snapshot().GetRunningAttempts(); len(running) != 0 {
		t.Fatalf("running attempts once the outcome was recorded %v", running)
	}
	c.onFinished(succeeded(attempt))
	c.completions.Wait()
	view.mu.Lock()
	defer view.mu.Unlock()
	if len(view.completions) != 1 || len(view.repeated) != 0 {
		t.Fatalf("a second outcome for one attempt, or one for an attempt the container does not run: %v %v", view.completions, view.repeated)
	}
}

func TestAnAttemptSentBeforeItsSupervisorsReadyMessageStillRuns(t *testing.T) {
	t.Parallel()
	server := newHostServer()
	c := newTestContainer(t, server)
	c.link.configure = func() *hostproto.Configure { return &hostproto.Configure{} }
	c.link.serve()
	attempt := uuid.NewString()
	c.dispatch(&hostproto.ClaimedTask{TaskId: uuid.NewString(), AttemptId: attempt})
	stream, err := linkClient(t, c.link).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for run := (*hostproto.RunAttempt)(nil); run == nil; {
		command, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		run = command.GetRun()
	}
	for _, message := range []*hostproto.SupervisorMessage{
		{Body: &hostproto.SupervisorMessage_Ready{Ready: &hostproto.SlotsReady{}}},
		{Body: &hostproto.SupervisorMessage_Finished{Finished: succeeded(attempt)}},
	} {
		if err := stream.Send(message); err != nil {
			t.Fatal(err)
		}
	}
	server.view.await(t, "the outcome of attempt "+attempt, func() bool { return server.view.completions[attempt] != nil })
}

func TestAnExitReportsItsMostSpecificCause(t *testing.T) {
	t.Parallel()
	failed := &hostproto.RunnerError{Type: "RuntimeError", Message: "the handler did not load"}
	code := func(n int32) *int32 { return &n }
	for _, row := range []struct {
		name    string
		state   containertypes.State
		inspect error
		causes  exitCauses
		reason  hostproto.ExitReason
		code    int32
	}{
		{name: "it crashed", state: containertypes.State{ExitCode: 139},
			reason: hostproto.ExitReason_EXIT_REASON_CRASHED, code: 139},
		{name: "it was stopped", state: containertypes.State{ExitCode: 143}, causes: exitCauses{stopping: true},
			reason: hostproto.ExitReason_EXIT_REASON_STOPPED, code: 143},
		{name: "its handler did not load", state: containertypes.State{ExitCode: 1}, causes: exitCauses{loadError: failed},
			reason: hostproto.ExitReason_EXIT_REASON_LOAD_ERROR, code: 1},
		{name: "the kernel killed it for memory", state: containertypes.State{ExitCode: 137, OOMKilled: true},
			reason: hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY, code: 137},
		{name: "its command failed", state: containertypes.State{ExitCode: 1}, causes: exitCauses{commandExit: code(7)},
			reason: hostproto.ExitReason_EXIT_REASON_EXITED, code: 7},
		{name: "its command ended", causes: exitCauses{commandExit: code(0)},
			reason: hostproto.ExitReason_EXIT_REASON_EXITED},
		{name: "its volume mount died", state: containertypes.State{ExitCode: 137}, causes: exitCauses{lost: "a volume mount stopped"},
			reason: hostproto.ExitReason_EXIT_REASON_LOST, code: 137},
		{name: "its exit could not be read", inspect: errors.New("no such container"),
			reason: hostproto.ExitReason_EXIT_REASON_CRASHED},
		{name: "it was stopped while its command failed", state: containertypes.State{ExitCode: 143}, causes: exitCauses{stopping: true, commandExit: code(7)},
			reason: hostproto.ExitReason_EXIT_REASON_STOPPED, code: 143},
		{name: "its command was killed for memory", state: containertypes.State{ExitCode: 137, OOMKilled: true}, causes: exitCauses{commandExit: code(137)},
			reason: hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY, code: 137},
		{name: "it was stopped and its exit could not be read", inspect: errors.New("no such container"), causes: exitCauses{stopping: true},
			reason: hostproto.ExitReason_EXIT_REASON_STOPPED},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			exit := exitOf(&row.state, row.inspect, row.causes)
			if exit.GetReason() != row.reason || exit.GetExitCode() != row.code {
				t.Fatalf("exit %v, want %v with code %d", exit, row.reason, row.code)
			}
			if row.causes.loadError != nil && exit.GetError() != row.causes.loadError {
				t.Fatalf("the exit lost the load error: %v", exit)
			}
			if row.causes.lost != "" && exit.GetMessage() != string(row.causes.lost) {
				t.Fatalf("the exit does not say its volume was lost: %v", exit)
			}
		})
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
	l, err := listenLink(t.Context(), testkit.ShortDir(t), linkInputs{
		log:       slog.New(slog.DiscardHandler),
		configure: func() *hostproto.Configure { return &hostproto.Configure{} },
		onMessage: func(context.Context, *hostproto.SupervisorMessage) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	l.serve()
	t.Cleanup(func() { l.close(0) })
	client := linkClient(t, l)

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

func newDatabaseNodeLink(t *testing.T) (*hostView, *container, hostproto.ContainerLinkClient) {
	t.Helper()
	server := newHostServer()
	c := newTestContainer(t, server)
	c.link.serve()
	return server.view, c, linkClient(t, c.link)
}

func linkClient(t *testing.T, l *link) hostproto.ContainerLinkClient {
	t.Helper()
	conn, err := grpc.NewClient("unix:"+filepath.Join(l.dir, linkSocketName), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return hostproto.NewContainerLinkClient(conn)
}

func TestDatabaseNodeReportReachesTheServerUnderItsOwnContainer(t *testing.T) {
	t.Parallel()
	view, c, client := newDatabaseNodeLink(t)
	directive, err := client.DatabaseNode(t.Context(), &hostproto.DatabaseNodeReport{ContainerId: uuid.NewString(), Sequence: 1, EngineUp: true})
	if err != nil || directive.GetRole() != hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY {
		t.Fatalf("the directive %v, %v", directive, err)
	}
	view.mu.Lock()
	reports := slices.Clone(view.nodeReports)
	view.mu.Unlock()
	if len(reports) != 1 || reports[0].GetContainerId() != c.id || !reports[0].GetEngineUp() {
		t.Fatalf("the server received %v for container %s", reports, c.id)
	}
}

func TestContainerHoldsOneDatabaseNodeCallOpen(t *testing.T) {
	t.Parallel()
	view, _, client := newDatabaseNodeLink(t)
	directive, err := client.DatabaseNode(t.Context(), &hostproto.DatabaseNodeReport{Sequence: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held := make(chan error, 1)
	go func() {
		_, err := client.DatabaseNode(ctx, &hostproto.DatabaseNodeReport{Sequence: 2, Held: directive})
		held <- err
	}()
	view.await(t, "the held report reaches the server", func() bool { return len(view.nodeReports) == 2 })
	if _, err := client.DatabaseNode(t.Context(), &hostproto.DatabaseNodeReport{Sequence: 3}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a second call beside the held one returned %v", err)
	}

	cancel()
	if err := <-held; status.Code(err) != codes.Canceled {
		t.Fatalf("the cancelled call returned %v", err)
	}
	if _, err := client.DatabaseNode(t.Context(), &hostproto.DatabaseNodeReport{Sequence: 4}); err != nil {
		t.Fatalf("the report that follows a cancelled one returned %v", err)
	}
}
