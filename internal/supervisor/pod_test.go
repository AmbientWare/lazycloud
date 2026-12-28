package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func (c *linkConn) configurePod(t *testing.T, pod *hostproto.PodProcess, controlSocket string) {
	t.Helper()
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: &hostproto.Configure{
		Pod: pod, ControlSocket: controlSocket,
	}}})
}

func (h *harness) exitResult(t *testing.T) error {
	t.Helper()
	select {
	case err := <-h.result:
		h.result <- err
		return err
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the supervisor did not exit")
		return nil
	}
}

func TestPodCommandExitEndsTheSupervisorWithItsCode(t *testing.T) {
	t.Setenv("WR_POD_SECRET", "hunter2-hunter2")
	h := startSupervisor(t)
	c := h.accept()
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: &hostproto.Configure{
		SecretEnv: []string{"WR_POD_SECRET"},
		Pod: &hostproto.PodProcess{
			Command:          []string{"sh", "-c", `echo "in $(pwd) $WR_POD_SECRET"; echo partial >&2; printf tail; kill -USR1 $$`},
			WorkingDirectory: t.TempDir(),
		},
	}}})
	m, output := c.until(t, func(m *hostproto.SupervisorMessage) bool { return m.GetCommandExited() != nil })
	if code := m.GetCommandExited().GetExitCode(); code != 128+int32(unix.SIGUSR1) {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(output[""], "in /") || !strings.Contains(output[""], Redacted) || strings.Contains(output[""], "hunter2") ||
		!strings.Contains(output[""], "partial") || !strings.HasSuffix(output[""], "tail") {
		t.Fatalf("pod output %q", output[""])
	}
	var exited *CommandExitedError
	if err := h.exitResult(t); !errors.As(err, &exited) || exited.Code != 128+int(unix.SIGUSR1) {
		t.Fatalf("run returned %v", err)
	}
}

// refusingPort binds a loopback port that refuses connections until listen
// is called, and that nothing else can take meanwhile.
func refusingPort(t *testing.T) (port int, listen func()) {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	unix.CloseOnExec(fd)
	t.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	bound, err := unix.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	return bound.(*unix.SockaddrInet4).Port, func() {
		if err := unix.Listen(fd, unix.SOMAXCONN); err != nil {
			t.Fatal(err)
		}
	}
}

// failingHealthCheck serves a health check that fails until pass is called.
// pass first waits for a second failed probe, which the supervisor sends
// only if the first did not make the pod ready.
func failingHealthCheck(t *testing.T) (port int, pass func()) {
	t.Helper()
	listener := testkit.Listen(t)
	healthy, probes := make(chan struct{}), make(chan struct{}, 2)
	server := &http.Server{ReadHeaderTimeout: testkit.WaitLimit, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-healthy:
			if r.URL.Path == "/healthz" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		default:
		}
		select {
		case probes <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return listener.Addr().(*net.TCPAddr).Port, func() {
		for range cap(probes) {
			select {
			case <-probes:
			case <-time.After(testkit.WaitLimit):
				t.Fatal("the supervisor did not probe the failing health check twice")
			}
		}
		close(healthy)
	}
}

func TestPodIsReadyOnceItsPortAnswersAndDrainStopsIt(t *testing.T) {
	t.Parallel()
	gates := map[string]func(*testing.T) (*hostproto.PodProcess, func()){
		"port": func(t *testing.T) (*hostproto.PodProcess, func()) {
			port, listen := refusingPort(t)
			return &hostproto.PodProcess{Ports: []int32{int32(port)}}, listen
		},
		"health check": func(t *testing.T) (*hostproto.PodProcess, func()) {
			port, pass := failingHealthCheck(t)
			return &hostproto.PodProcess{Health: &hostproto.HealthCheck{Path: "healthz", Port: int32(port)}}, pass
		},
		"health command": func(t *testing.T) (*hostproto.PodProcess, func()) {
			passing := filepath.Join(t.TempDir(), "passing")
			return &hostproto.PodProcess{Health: &hostproto.HealthCheck{Command: []string{"test", "-e", passing}}}, func() {
				if err := os.WriteFile(passing, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		},
	}
	for name, gate := range gates {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pod, open := gate(t)
			pod.Command = []string{"sh", "-c", "echo started; exec sleep 100"}
			h := startSupervisor(t)
			c := h.accept()
			c.configurePod(t, pod, "")
			ready := false
			c.until(t, func(m *hostproto.SupervisorMessage) bool {
				ready = ready || isReady(m)
				return strings.Contains(m.GetOutput().GetData(), "started")
			})
			if ready {
				t.Fatal("the pod was ready before its gate opened")
			}
			open()
			c.until(t, isReady)
			c.drain(t)
			if err := h.exitResult(t); err != nil {
				t.Fatalf("drained pod returned %v", err)
			}
		})
	}
}

func TestPodCommandGetsItsStopSignalOnEveryStop(t *testing.T) {
	t.Parallel()
	stops := map[string]func(*testing.T, *harness, *linkConn){
		"drain": func(t *testing.T, h *harness, c *linkConn) {
			c.drain(t)
			if err := h.exitResult(t); err != nil {
				t.Fatalf("drained pod returned %v", err)
			}
		},
		"supervisor stop": func(t *testing.T, h *harness, _ *linkConn) {
			h.cancel()
			if err := h.exitResult(t); !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped supervisor returned %v", err)
			}
		},
	}
	const pastDefault = int(killGrace/time.Second) + 1
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clean := filepath.Join(t.TempDir(), "clean")
			h := startSupervisor(t)
			c := h.accept()
			c.configurePod(t, &hostproto.PodProcess{
				Command:    []string{"sh", "-c", fmt.Sprintf(`trap "" TERM; trap 'sleep %d; : > "$0"; exit 0' INT; echo started; sleep 100`, pastDefault), clean},
				StopSignal: "INT", StopGraceSeconds: int32(testkit.WaitLimit.Seconds()),
			}, "")
			c.until(t, said("", "started"))
			stop(t, h, c)
			if _, err := os.Stat(clean); err != nil {
				t.Fatalf("the command did not shut down cleanly: %v", err)
			}
		})
	}
}

func TestPodThatFailsItsHealthCommandAfterReadyIsReportedUnhealthy(t *testing.T) {
	t.Parallel()
	answering := filepath.Join(t.TempDir(), "answering")
	if err := os.WriteFile(answering, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := startSupervisor(t)
	c := h.accept()
	c.configurePod(t, &hostproto.PodProcess{
		Command: []string{"sleep", "100"},
		Health:  &hostproto.HealthCheck{Command: []string{"test", "-e", answering}, IntervalSeconds: 1, Failures: 2},
	}, "")
	c.until(t, isReady)
	if err := os.Remove(answering); err != nil {
		t.Fatal(err)
	}
	c.until(t, func(m *hostproto.SupervisorMessage) bool { return m.GetUnhealthy() != nil })
}

func TestIdlePodServesTheControlAPIUntilDrained(t *testing.T) {
	t.Parallel()
	h := startSupervisor(t)
	c := h.accept()
	socket := filepath.Join(filepath.Dir(h.socket), "control.sock")
	c.configurePod(t, &hostproto.PodProcess{}, socket)
	c.until(t, isReady)
	if info, err := os.Stat(socket); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("control socket %v %v", info, err)
	}
	ctl := &controlHarness{t: t, socket: socket, client: unixClient(socket)}
	cwd := t.TempDir()
	var p apitypes.Process
	if status, _ := ctl.do(http.MethodPost, "/processes", apitypes.ProcessRequest{Args: []string{"sleep", "100"}, Cwd: &cwd}, &p); status != http.StatusCreated {
		t.Fatalf("start: %d", status)
	}

	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Detach{Detach: &hostproto.Detach{}}})
	c.until(t, func(m *hostproto.SupervisorMessage) bool { return m.GetDetached() != nil })
	if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the control socket remains after a detach: %v", err)
	}
	close(c.end)
	c = h.accept()
	c.until(t, isReady)
	var got apitypes.Process
	if status, _ := ctl.do(http.MethodGet, "/processes/"+p.ProcessId, nil, &got); status != http.StatusOK || !got.Running {
		t.Fatalf("the process after a detach and reconnect: %d %+v", status, got)
	}

	c.drain(t)
	if err := h.exitResult(t); err != nil {
		t.Fatalf("drained idle pod returned %v", err)
	}
	if err := unix.Kill(p.Pid, 0); !errors.Is(err, unix.ESRCH) {
		t.Fatalf("process %d after the drain: %v", p.Pid, err)
	}
}
