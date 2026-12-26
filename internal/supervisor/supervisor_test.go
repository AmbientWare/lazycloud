package supervisor

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type linkServer struct {
	hostproto.UnimplementedContainerLinkServer
	conns     chan *linkConn
	nodeCalls chan *nodeCall
}

type linkConn struct {
	stream hostproto.ContainerLink_ConnectServer
	msgs   chan *hostproto.SupervisorMessage
	end    chan struct{}
}

func (l *linkServer) Connect(stream hostproto.ContainerLink_ConnectServer) error {
	c := &linkConn{stream: stream, msgs: make(chan *hostproto.SupervisorMessage, 1024), end: make(chan struct{})}
	l.conns <- c
	received := make(chan struct{})
	go func() {
		defer close(received)
		defer close(c.msgs)
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			c.msgs <- m
		}
	}()
	select {
	case <-c.end:
		return errors.New("link ended by test")
	case <-received:
		return nil
	}
}

type harness struct {
	t      *testing.T
	socket string
	server *linkServer
	grpc   *grpc.Server
	result chan error
	cancel context.CancelFunc
}

func startSupervisor(t *testing.T, configure ...func(*Config)) *harness {
	t.Helper()
	runtime, err := filepath.Abs("testdata/runtime/3.12")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYTHONPATH", runtime)
	dir := testkit.ShortDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{
		t: t, socket: filepath.Join(dir, "agent.sock"), server: &linkServer{conns: make(chan *linkConn, 4), nodeCalls: make(chan *nodeCall)},
		result: make(chan error, 1), cancel: cancel,
	}
	h.listen()
	cfg := Config{Socket: h.socket, RefusedCredentialRetry: time.Second, Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	for _, fn := range configure {
		fn(&cfg)
	}
	go func() { h.result <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-h.result:
			t.Logf("supervisor stopped: %v", err)
		case <-time.After(testkit.WaitLimit):
			t.Error("supervisor did not stop")
		}
		h.grpc.Stop()
	})
	return h
}

func (h *harness) listen() {
	h.t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(h.t.Context(), "unix", h.socket)
	if err != nil {
		h.t.Fatal(err)
	}
	h.grpc = grpc.NewServer()
	hostproto.RegisterContainerLinkServer(h.grpc, h.server)
	go func() { _ = h.grpc.Serve(listener) }()
}

// awaitRedial returns once the supervisor dials the agent socket again,
// which it does only after it saw its link end.
func (h *harness) awaitRedial() {
	h.t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(h.t.Context(), "unix", h.socket)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if err := listener.(*net.UnixListener).SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
		h.t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		h.t.Fatalf("the supervisor did not dial again: %v", err)
	}
	_ = conn.Close()
}

func (h *harness) accept() *linkConn {
	h.t.Helper()
	select {
	case c := <-h.server.conns:
		return c
	case <-time.After(testkit.WaitLimit):
		h.t.Fatal("supervisor did not connect")
		return nil
	}
}

func (c *linkConn) send(t *testing.T, command *hostproto.SupervisorCommand) {
	t.Helper()
	if err := c.stream.Send(command); err != nil {
		t.Fatal(err)
	}
}

func (c *linkConn) configure(t *testing.T, handler string, slots int32) {
	t.Helper()
	workspace, err := filepath.Abs("testdata/workspace")
	if err != nil {
		t.Fatal(err)
	}
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: &hostproto.Configure{
		Handler: handler, Slots: slots, RunnerCommand: []string{"python3", "-m", "runner"}, WorkingDirectory: workspace,
	}}})
}

func (c *linkConn) run(t *testing.T, attempt, input string, upstream ...*hostproto.DependencyResult) {
	t.Helper()
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Run{Run: &hostproto.RunAttempt{
		TaskId: "task-" + attempt, AttemptId: attempt, Dependencies: upstream,
		Input: []byte(input),
	}}})
}

func (c *linkConn) until(t *testing.T, match func(*hostproto.SupervisorMessage) bool) (*hostproto.SupervisorMessage, map[string]string) {
	t.Helper()
	output := map[string]string{}
	timeout := time.After(testkit.WaitLimit)
	for {
		select {
		case m, ok := <-c.msgs:
			if !ok {
				t.Fatal("link closed")
			}
			if o := m.GetOutput(); o != nil {
				output[o.GetAttemptId()] += o.GetData()
			}
			if match(m) {
				return m, output
			}
		case <-timeout:
			t.Fatal("timed out waiting for a supervisor message")
		}
	}
}

func isReady(m *hostproto.SupervisorMessage) bool { return m.GetReady() != nil }

func said(attempt, text string) func(*hostproto.SupervisorMessage) bool {
	return func(m *hostproto.SupervisorMessage) bool {
		return m.GetOutput().GetAttemptId() == attempt && strings.Contains(m.GetOutput().GetData(), text)
	}
}

func finished(attempt string) func(*hostproto.SupervisorMessage) bool {
	return func(m *hostproto.SupervisorMessage) bool { return m.GetFinished().GetAttemptId() == attempt }
}

func succeeded(t *testing.T, attempt string) func(*hostproto.SupervisorMessage) bool {
	return func(m *hostproto.SupervisorMessage) bool {
		t.Helper()
		if m.GetFinished().GetAttemptId() != attempt {
			return false
		}
		if m.GetFinished().GetSuccess() == nil {
			t.Fatalf("attempt %s: %v", attempt, m)
		}
		return true
	}
}

// each matches once every one of matches has matched a message.
func each(matches ...func(*hostproto.SupervisorMessage) bool) func(*hostproto.SupervisorMessage) bool {
	seen := make([]bool, len(matches))
	return func(m *hostproto.SupervisorMessage) bool {
		for i, match := range matches {
			seen[i] = seen[i] || match(m)
		}
		return !slices.Contains(seen, false)
	}
}

func release(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (c *linkConn) drain(t *testing.T) {
	t.Helper()
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Drain{Drain: &hostproto.Drain{}}})
}

func (c *linkConn) cancel(t *testing.T, attempt string) {
	t.Helper()
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Cancel{Cancel: &hostproto.CancelSlot{AttemptId: attempt}}})
}

func TestSupervisorRunsAttemptsWithTheirOutput(t *testing.T) {
	t.Run("a runner per slot", func(t *testing.T) {
		h := startSupervisor(t)
		c := h.accept()
		c.configure(t, "app:handle", 1)
		c.until(t, each(isReady, said("", "app imported")))

		c.run(t, "a1", `{"args": ["total", [1200, 3500, 800]]}`)
		m, output := c.until(t, finished("a1"))
		if got := string(m.GetFinished().GetSuccess().GetResult()); got != "5500" {
			t.Fatalf("result %q, finished %v", got, m)
		}
		if !strings.Contains(output["a1"], "summing 3 values") || !strings.Contains(output["a1"], "stderr line") {
			t.Fatalf("attempt output %q", output["a1"])
		}

		c.run(t, "a2", `{"args": ["nope"]}`)
		m, _ = c.until(t, finished("a2"))
		failure := m.GetFinished().GetFailure()
		if failure.GetKind() != hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_USER_ERROR || failure.GetError().GetType() != "ValueError" {
			t.Fatalf("failure %v", failure)
		}

		// The arguments get an upstream result in place of the reference to
		// it.
		const upstream = "0199c0de-0000-7000-8000-000000000001"
		chained := `{"args": ["total", [1, {"$task": "` + upstream + `"}]]}`
		c.run(t, "chained", chained, &hostproto.DependencyResult{
			TaskId: upstream, Data: []byte("41"),
		})
		m, _ = c.until(t, finished("chained"))
		if got := string(m.GetFinished().GetSuccess().GetResult()); got != "42" {
			t.Fatalf("chained result %q, finished %v", got, m)
		}
		c.run(t, "hung", `{"args": ["hang"]}`)
		c.until(t, said("hung", "hanging"))
		c.cancel(t, "hung")
		c.run(t, "next", `{"args": ["total", [1, 2]]}`)
		m, _ = c.until(t, func(m *hostproto.SupervisorMessage) bool { return m.GetFinished() != nil })
		if m.GetFinished().GetAttemptId() != "next" || string(m.GetFinished().GetSuccess().GetResult()) != "3" {
			t.Fatalf("after cancel: %v", m)
		}

		c.run(t, "boom", `{"args": ["crash"]}`)
		m, output = c.until(t, finished("boom"))
		failure = m.GetFinished().GetFailure()
		if failure.GetKind() != hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_CRASHED || !strings.Contains(output["boom"], "crashing") {
			t.Fatalf("crash: %v, output %q", failure, output["boom"])
		}
		c.run(t, "after", `{"args": ["total", [4]]}`)
		m, _ = c.until(t, finished("after"))
		if string(m.GetFinished().GetSuccess().GetResult()) != "4" {
			t.Fatalf("after crash: %v", m)
		}

		// Commands are handled in order, so the refusal of an attempt sent
		// after the drain shows the drain took hold while "slow" still ran.
		gate := filepath.Join(t.TempDir(), "release")
		c.run(t, "slow", `{"args": ["wait", "`+gate+`"]}`)
		c.until(t, said("slow", "waiting"))
		c.drain(t)
		c.run(t, "late", `{"args": ["total", [1]]}`)
		m, _ = c.until(t, finished("late"))
		if m.GetFinished().GetFailure() == nil {
			t.Fatalf("an attempt sent after the drain: %v", m)
		}
		release(t, gate)
		m, _ = c.until(t, finished("slow"))
		if string(m.GetFinished().GetSuccess().GetResult()) != `"released"` {
			t.Fatalf("drained attempt: %v", m)
		}
		if err := h.exitResult(t); err != nil {
			t.Fatalf("drain returned %v", err)
		}
	})

	t.Run("slots sharing one runner", func(t *testing.T) {
		h := startSupervisor(t)
		c := h.accept()
		c.configureWith(t, &hostproto.Configure{Handler: "app:handle", Slots: 2, InProcess: true})
		c.until(t, isReady)

		// Neither attempt ends before the gate opens, so two of them
		// waiting are two attempts running at once.
		gate := filepath.Join(t.TempDir(), "release")
		c.run(t, "s1", `{"args": ["wait", "`+gate+`"]}`)
		c.run(t, "s2", `{"args": ["wait", "`+gate+`"]}`)
		waiting := 0
		c.until(t, func(m *hostproto.SupervisorMessage) bool {
			if m.GetFinished() != nil {
				t.Fatalf("an attempt ended before its gate opened: %v", m)
			}
			waiting += strings.Count(m.GetOutput().GetData(), "waiting")
			return waiting == 2
		})
		release(t, gate)
		c.until(t, each(succeeded(t, "s1"), succeeded(t, "s2")))

		c.run(t, "hung", `{"args": ["hang"]}`)
		c.run(t, "sibling", `{"args": ["wait", "`+gate+`.never"]}`)
		c.until(t, each(said("hung", ""), said("sibling", "")))
		c.cancel(t, "hung")
		m, _ := c.until(t, func(m *hostproto.SupervisorMessage) bool { return m.GetFinished() != nil })
		if m.GetFinished().GetAttemptId() != "sibling" ||
			m.GetFinished().GetFailure().GetKind() != hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_CRASHED {
			t.Fatalf("after cancel: %v", m)
		}
		c.run(t, "next", `{"args": ["total", [2, 3]]}`)
		m, _ = c.until(t, finished("next"))
		if string(m.GetFinished().GetSuccess().GetResult()) != "5" {
			t.Fatalf("after restart: %v", m)
		}
	})
}

func TestAReloadRunsTheSyncedCodeOnceRunningAttemptsEnd(t *testing.T) {
	for name, shared := range map[string]bool{"a runner per slot": false, "slots sharing one runner": true} {
		t.Run(name, func(t *testing.T) {
			h := startSupervisor(t)
			c := h.accept()
			workspace := t.TempDir()
			write := func(version string) {
				t.Helper()
				program := `import os, time

def handle(gate=None):
    print("started", flush=True)
    while gate and not os.path.exists(gate):
        time.sleep(0.01)
    return "` + version + `"
`
				if err := os.WriteFile(filepath.Join(workspace, "app.py"), []byte(program), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			returned := func(attempt, version string) func(*hostproto.SupervisorMessage) bool {
				ended := succeeded(t, attempt)
				return func(m *hostproto.SupervisorMessage) bool {
					t.Helper()
					if !ended(m) {
						return false
					}
					if got := string(m.GetFinished().GetSuccess().GetResult()); got != `"`+version+`"` {
						t.Fatalf("attempt %s ran the %s code, want %q", attempt, got, version)
					}
					return true
				}
			}
			write("old")
			c.configureWith(t, &hostproto.Configure{Handler: "app:handle", Slots: 2, InProcess: shared, WorkingDirectory: workspace})
			c.until(t, isReady)

			gate := filepath.Join(t.TempDir(), "release")
			c.run(t, "running", `{"args": ["`+gate+`"]}`)
			c.until(t, said("running", "started"))
			write("edited")
			c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Reload{Reload: &hostproto.Reload{}}})
			release(t, gate)
			c.until(t, returned("running", "old"))
			c.run(t, "first", `{"args": [null]}`)
			c.run(t, "second", `{"args": [null]}`)
			c.until(t, each(returned("first", "edited"), returned("second", "edited")))
		})
	}
}

func TestSupervisorRestatesAttemptsFinishedWhileDisconnected(t *testing.T) {
	h := startSupervisor(t)
	c := h.accept()
	c.configure(t, "app:handle", 2)
	if m, _ := c.until(t, isReady); !m.GetReady().GetAdmits() {
		t.Fatalf("the supervisor's first ready message %v; want it to say it admits", m.GetReady())
	}
	dir := t.TempDir()
	awayGate, awayDone, backGate := filepath.Join(dir, "away"), filepath.Join(dir, "away-done"), filepath.Join(dir, "back")
	c.run(t, "away", `{"args": ["wait", "`+awayGate+`", "`+awayDone+`"]}`)
	c.run(t, "back", `{"args": ["wait", "`+backGate+`"]}`)
	c.until(t, each(said("away", "waiting"), said("back", "waiting")))
	h.grpc.Stop()
	// A result sent on a link the supervisor has not yet seen end is lost,
	// so the attempt finishes only once the supervisor knows.
	h.awaitRedial()
	release(t, awayGate)
	testkit.Eventually(t, "the attempt finishes", func() bool {
		_, err := os.Stat(awayDone)
		return err == nil
	})

	h.listen()
	c = h.accept()
	c.configure(t, "app:handle", 2)
	m, _ := c.until(t, isReady)
	running := slices.Sorted(slices.Values(m.GetReady().GetRunningAttempts()))
	if !slices.Equal(running, []string{"away", "back"}) {
		t.Fatalf("restated running attempts %v", running)
	}
	if !m.GetReady().GetAdmits() {
		t.Fatalf("the supervisor's ready message after it connected again %v; want it to say it admits", m.GetReady())
	}
	release(t, backGate)
	c.until(t, each(succeeded(t, "away"), succeeded(t, "back")))
}

func childProcesses(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var children []string
	for _, entry := range entries {
		if parentPID(entry.Name()) == os.Getpid() {
			children = append(children, entry.Name())
		}
	}
	return children
}

func TestSupervisorReapsOrphanedProcesses(t *testing.T) {
	// Linux re-parents an orphan to its nearest subreaper, so this process
	// gets the orphans PID 1 gets in a container.
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0); err != nil {
			t.Error(err)
		}
	})
	h := startSupervisor(t, func(cfg *Config) { cfg.Reap = true })
	c := h.accept()
	c.configureWith(t, &hostproto.Configure{Handler: "app:handle", Slots: 1})
	c.until(t, isReady)
	before := childProcesses(t)
	c.run(t, "orphan", `{"args": ["orphan"]}`)
	c.until(t, succeeded(t, "orphan"))
	testkit.Eventually(t, "the orphaned process is reaped", func() bool {
		return !slices.ContainsFunc(childProcesses(t), func(pid string) bool { return !slices.Contains(before, pid) })
	})
}
