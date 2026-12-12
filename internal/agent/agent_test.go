//go:build hostruntime

package agent

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const (
	preparing = hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING
	starting  = hostproto.ContainerPhase_CONTAINER_PHASE_STARTING
	ready     = hostproto.ContainerPhase_CONTAINER_PHASE_READY
	exited    = hostproto.ContainerPhase_CONTAINER_PHASE_EXITED
)

func result(t *testing.T, c *hostproto.CompleteTaskRequest) string {
	t.Helper()
	success := c.GetSuccess()
	if success == nil || success.GetEncoding() != hostproto.PayloadEncoding_PAYLOAD_ENCODING_JSON {
		t.Fatalf("expected a JSON success, got %v", c)
	}
	return string(success.GetResult())
}

func (e *env) startReady(s *serverSession, slots int32) string {
	e.t.Helper()
	start := e.startCommand("app:handle", slots)
	id := start.GetStart().GetContainerId()
	began := time.Now()
	s.send(e.t, start)
	report := s.phase(e.t, id, ready)
	readyAt := report.GetObservedAt().AsTime()
	s.acked(e.t, start.GetCommandId())
	if phases := s.phases(id); !slices.Equal(phases, []hostproto.ContainerPhase{preparing, starting, ready}) {
		e.t.Fatalf("container %s was reported in %v on its way to READY", id, phases)
	}
	for _, kind := range []hostproto.StartupStageKind{
		hostproto.StartupStageKind_STARTUP_STAGE_KIND_IMAGE, hostproto.StartupStageKind_STARTUP_STAGE_KIND_SOURCE,
		hostproto.StartupStageKind_STARTUP_STAGE_KIND_CREATE, hostproto.StartupStageKind_STARTUP_STAGE_KIND_RUNTIME,
	} {
		if !slices.ContainsFunc(report.GetStartup(), func(stage *hostproto.StartupStage) bool {
			return stage.GetKind() == kind && !stage.GetFinishedAt().AsTime().Before(stage.GetStartedAt().AsTime())
		}) {
			e.t.Fatalf("container %s reached READY without a %v stage that ends after it starts: %v", id, kind, report.GetStartup())
		}
	}
	startedAt := s.phase(e.t, id, starting).GetObservedAt().AsTime()
	e.t.Logf("start command to STARTING (image, source download and extract, docker create and start): %s; STARTING to READY (supervisor and %d runners loaded): %s",
		startedAt.Sub(began), slots, readyAt.Sub(startedAt))
	return id
}

func (e *env) workspace(container string) string {
	return filepath.Join(e.stateDir, "containers", container, "workspace")
}

func TestAgentRunsTasksThenStops(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	s := e.session()
	if len(s.hello.GetContainers()) != 0 || s.hello.GetCapacity().GetCpuMillis() != testHostCPUMillis {
		t.Fatalf("hello %v", s.hello)
	}
	id := e.startReady(s, 2)
	inspect, err := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	topology, err := detectTopology(cpuRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := inspect.Container.HostConfig.NanoCPUs, int64(topology.VCPUs(testHostCPUMillis))*1_000_000; got != want {
		t.Fatalf("container CPU quota %d, want %d for %d threads on %d cores", got, want, topology.Threads, topology.Cores)
	}

	claimed := time.Now()
	attempt := e.task(id, `{"args": ["total", [1200, 3500, 800]]}`)
	if got := result(t, e.completion(attempt)); got != "5500" {
		t.Fatalf("result %q", got)
	}
	t.Logf("queued task to completion on a ready container: %s", time.Since(claimed))
	if out := e.server.output(attempt); !strings.Contains(out, "summing 3 values") || !strings.Contains(out, "stderr line") {
		t.Fatalf("attempt output %q", out)
	}

	held, hung := e.task(id, `{"args": ["wait", "release"]}`), e.task(id, `{"args": ["hang"]}`)
	testkit.Eventually(t, "two attempts fill the container's slots", func() bool {
		return strings.Contains(e.server.output(held), "waiting") && strings.Contains(e.server.output(hung), "hanging")
	})
	s.send(t, cancelCommand(id, hung))
	if got := result(t, e.completion(e.task(id, `{"args": ["total", [1, 2]]}`))); got != "3" {
		t.Fatalf("on the slot of a cancelled attempt %q", got)
	}
	early := uuid.NewString()
	cancel := cancelCommand(id, early)
	s.send(t, cancel)
	s.acked(t, cancel.GetCommandId())
	e.server.enqueue(id, &hostproto.ClaimedTask{
		TaskId: uuid.NewString(), AttemptId: early, AttemptNumber: 1,
		InputEncoding: hostproto.PayloadEncoding_PAYLOAD_ENCODING_JSON, Input: []byte(`{"args": ["hang"]}`),
	})
	if got := result(t, e.completion(e.task(id, `{"args": ["total", [2]]}`))); got != "2" {
		t.Fatalf("after an attempt cancelled before its claim %q", got)
	}
	if err := os.WriteFile(filepath.Join(e.workspace(id), "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := result(t, e.completion(held)); got != `"released"` {
		t.Fatalf("the attempt beside the cancelled one %q", got)
	}

	stop := stopCommand(id, 10)
	s.send(t, stop)
	report := s.phase(t, id, exited)
	if report.GetExit().GetReason() != hostproto.ExitReason_EXIT_REASON_STOPPED {
		t.Fatalf("exit %v", report.GetExit())
	}
	testkit.Eventually(e.t, "container and its directory are removed", func() bool {
		_, err := os.Stat(filepath.Join(e.stateDir, "containers", id))
		return e.containers() == 0 && os.IsNotExist(err)
	})
	s.send(t, &hostproto.ServerMessage{CommandId: "again", Body: e.startCommand("app:handle", 2).GetBody()})
	s.acked(t, "again")
}

func TestAgentReportsLoadAndStartFailures(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	s := e.session()
	for _, row := range []struct {
		name  string
		start func(*testing.T) *hostproto.ServerMessage
		check func(*hostproto.ContainerExit) bool
	}{
		{name: "handler fails to load", start: func(*testing.T) *hostproto.ServerMessage {
			return e.startCommand("broken:handle", 2)
		}, check: func(exit *hostproto.ContainerExit) bool {
			return exit.GetReason() == hostproto.ExitReason_EXIT_REASON_LOAD_ERROR && exit.GetError().GetType() == "RuntimeError" &&
				strings.Contains(exit.GetError().GetTraceback(), "broken.py")
		}},
		{name: "source digest mismatch", start: func(*testing.T) *hostproto.ServerMessage {
			corrupt := e.startCommand("app:handle", 1)
			corrupt.GetStart().Source = &hostproto.Source{Sha256: strings.Repeat("0", 64), Url: e.source.GetUrl()}
			return corrupt
		}, check: func(exit *hostproto.ContainerExit) bool {
			return exit.GetReason() == hostproto.ExitReason_EXIT_REASON_START_FAILED && exit.GetMessage() == "the machine could not fetch the container's source"
		}},
		{name: "image its registry does not have", start: func(t *testing.T) *hostproto.ServerMessage {
			missing := e.startCommand("app:handle", 1)
			missing.GetStart().Image = startTestRegistry(t) + "/missing:latest"
			missing.GetStart().Layers = nil
			return missing
		}, check: func(exit *hostproto.ContainerExit) bool {
			return exit.GetReason() == hostproto.ExitReason_EXIT_REASON_START_FAILED &&
				strings.HasPrefix(exit.GetMessage(), "image ") &&
				strings.HasSuffix(exit.GetMessage(), "/missing:latest for "+platforms.DefaultString()+" was not found in its registry")
		}},
		{name: "image without grants", start: func(t *testing.T) *hostproto.ServerMessage {
			ungranted := e.startCommand("app:handle", 1)
			ungranted.GetStart().Image = copyOf(t, ungrantedImage)
			ungranted.GetStart().Layers = nil
			if _, err := e.docker.ImageRemove(t.Context(), copyOf(t, ungrantedImage), client.ImageRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
				t.Fatal(err)
			}
			return ungranted
		}, check: func(exit *hostproto.ContainerExit) bool {
			return exit.GetReason() == hostproto.ExitReason_EXIT_REASON_START_FAILED
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			start := row.start(t)
			s.send(t, start)
			if exit := s.phase(t, start.GetStart().GetContainerId(), exited).GetExit(); !row.check(exit) {
				t.Fatalf("exit %v", exit)
			}
		})
	}
	testkit.Eventually(t, "failed containers are removed", func() bool { return e.containers() == 0 })
}

func TestAgentAdoptsRunningContainersAfterRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.startAgent()
	s := e.session()
	id := e.startReady(s, 2)
	hostKey, _ := sshKey(t)
	_, authority := sshKey(t)
	start := e.podCommand(&hostproto.PodWorkload{
		Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000},
		Ssh: &hostproto.SshServer{HostKey: hostKey, UserAuthority: string(authority)},
	})
	pod := start.GetStart().GetContainerId()
	s.send(t, start)
	s.phase(t, pod, ready)
	labels, err := exec.CommandContext(t.Context(), "docker", "inspect", "-f", "{{json .Config.Labels}}", "lazycloud-"+pod).Output()
	if err != nil || strings.Contains(string(labels), "PRIVATE KEY") || !strings.Contains(string(labels), labelPod) {
		t.Fatalf("pod labels %s: %v", labels, err)
	}
	attempt := e.task(id, `{"args": ["wait", "release"]}`)
	testkit.Eventually(e.t, "the attempt runs", func() bool { return strings.Contains(e.server.output(attempt), "waiting") })
	first.stop()

	restarted := time.Now()
	e.startAgent()
	s = e.session()
	if len(s.hello.GetContainers()) != 2 {
		t.Fatalf("hello after restart %v", s.hello.GetContainers())
	}
	report := s.phase(t, id, ready)
	if running := report.GetRunningAttempts(); len(running) != 1 || running[0] != attempt {
		t.Fatalf("running attempts after restart %v", running)
	}
	t.Logf("agent restart to adopted container ready: %s", time.Since(restarted))
	if err := os.WriteFile(filepath.Join(e.workspace(id), "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := result(t, e.completion(attempt)); got != `"released"` {
		t.Fatalf("attempt that outlived the agent %q", got)
	}
	if got := result(t, e.completion(e.task(id, `{"args": ["wait", "release"]}`))); got != `"released"` {
		t.Fatalf("after adoption %q", got)
	}

	s.phase(t, pod, ready)
	if listing := e.server.data.forward(t, portHead(pod, 8000, "/"), ""); listing.status != http.StatusOK || !strings.Contains(listing.body, "app.py") {
		t.Fatalf("port 8000 after adoption: %+v", listing)
	}
	head := controlHead(pod, http.MethodGet, "/ssh")
	head.GetControl().Headers = []*hostproto.Header{{Name: "Connection", Value: "Upgrade"}, {Name: "Upgrade", Value: supervisor.TunnelProtocol}}
	m, err := e.server.data.tunnel(t, head).stream.Recv()
	if err != nil || !strings.HasPrefix(string(m.GetData()), "SSH-2.0-") {
		t.Fatalf("SSH tunnel after adoption: %v %v", m, err)
	}
}

func TestAgentKeepsItsContainersAcrossAServerRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	id := e.startReady(e.session(), 1)

	e.grpc.Stop()
	stopped := time.Now()
	e.grpc, _ = e.server.serve(t, e.address)
	s := e.session()
	t.Logf("server restart to new session: %s", time.Since(stopped))
	if reports := s.hello.GetContainers(); len(reports) != 1 || reports[0].GetContainerId() != id || reports[0].GetPhase() != ready {
		t.Fatalf("hello after the server restarted %v", reports)
	}
	if got := result(t, e.completion(e.task(id, `{"args": ["total", [2]]}`))); got != "2" {
		t.Fatalf("after the server restarted %q", got)
	}
}
