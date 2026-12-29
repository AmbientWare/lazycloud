package traffictest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/serverlink"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

// Config is a program's on a machine of its own, whose server serves what
// register adds to it.
func Config(t testing.TB, register ...func(grpc.ServiceRegistrar)) traffic.Config {
	t.Helper()
	identity, err := traffic.NewPodIdentity()
	if err != nil {
		t.Fatal(err)
	}
	listener := testkit.Listen(t)
	server := grpc.NewServer()
	for _, add := range register {
		add(server)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return traffic.Config{
		Build: "test", Server: serverlink.Server{Address: listener.Addr().String(), Plaintext: true}, HostToken: "host",
		SocketDir: testkit.ShortDir(t), Gateway: netip.MustParseAddr("127.0.0.1"), PodAddress: "127.0.0.1:0", PodIdentity: identity,
	}
}

type Program struct {
	Ended   <-chan struct{}
	Control string
	stream  hostproto.TrafficControl_AttachClient

	revision int64
	mu       sync.Mutex
	changed  chan struct{}
	report   *hostproto.TrafficReport
}

// Start runs the program with cfg, whose Control it sets when it has none.
func Start(t testing.TB, cfg traffic.Config, logs io.Writer) *Program {
	t.Helper()
	ended := Run(t, &cfg, logs)
	p := Attach(t, cfg.Control)
	p.Ended, p.Control = ended, cfg.Control
	return p
}

// Run runs the program with cfg for an agent of the caller's own and returns
// once it serves cfg.Control, which it sets when cfg has none.
func Run(t testing.TB, cfg *traffic.Config, logs io.Writer) (ended <-chan struct{}) {
	t.Helper()
	if cfg.Control == "" {
		cfg.Control = filepath.Join(testkit.ShortDir(t), "control.sock")
	}
	config := *cfg
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan struct{})
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var failure error
	go func() {
		defer close(done)
		failure = traffic.Run(ctx, config, log, nil, func() { close(ready) })
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-ready:
	case <-done:
		t.Fatalf("the traffic program ended as it started: %v", failure)
	}
	return done
}

// Attach directs the program that serves control, as an agent that started
// after it does.
func Attach(t testing.TB, control string) *Program {
	t.Helper()
	stream, err := hostproto.NewTrafficControlClient(testkit.DialUnix(t, control)).Attach(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := &Program{stream: stream, changed: make(chan struct{})}
	go func() {
		for {
			report, err := stream.Recv()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.report = report
			close(p.changed)
			p.changed = make(chan struct{})
			p.mu.Unlock()
		}
	}()
	return p
}

func (p *Program) Tell(t testing.TB, state *hostproto.TrafficState) {
	t.Helper()
	p.revision++
	state.Revision = p.revision
	if err := p.stream.Send(state); err != nil {
		t.Fatal(err)
	}
	p.Await(t, "the state it was told holds", func(r *hostproto.TrafficReport) bool { return r.GetApplied() == state.GetRevision() })
}

func (p *Program) Await(t testing.TB, what string, ok func(*hostproto.TrafficReport) bool) *hostproto.TrafficReport {
	t.Helper()
	limit := time.After(testkit.WaitLimit)
	for {
		p.mu.Lock()
		report, changed := p.report, p.changed
		p.mu.Unlock()
		if report != nil && ok(report) {
			return report
		}
		select {
		case <-changed:
		case <-limit:
			t.Fatalf("timed out waiting for the traffic program to report that %s; it last reported %v", what, report)
		}
	}
}

func Running(ctx context.Context, socketDir string) ([]int, error) {
	controls, err := filepath.Glob(filepath.Join(socketDir, traffic.ControlDir, "*.sock"))
	if err != nil {
		return nil, fmt.Errorf("list traffic programs: %w", err)
	}
	var running []int
	for _, control := range controls {
		if pid, err := traffic.Process(ctx, control); err == nil {
			running = append(running, pid)
		}
	}
	return running, nil
}

// Kill ends the traffic programs an agent started under socketDir, which
// outlive it.
func Kill(ctx context.Context, socketDir string) error {
	running, err := Running(ctx, socketDir)
	errs := []error{err}
	for _, pid := range running {
		if pid != os.Getpid() {
			errs = append(errs, unix.Kill(pid, unix.SIGKILL))
		}
	}
	return errors.Join(errs...)
}

func ServeSocket(t testing.TB, dir, socket string, handler http.Handler) *http.Server {
	t.Helper()
	listener := ListenSocket(t, dir, socket)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func ListenSocket(t testing.TB, dir, socket string) net.Listener {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, socket))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}
