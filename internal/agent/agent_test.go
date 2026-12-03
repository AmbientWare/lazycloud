//go:build hostruntime

package agent

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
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

func acked(id string) func(*hostproto.HostMessage) bool {
	return func(m *hostproto.HostMessage) bool { return m.GetAck().GetCommandId() == id }
}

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
	s.phase(e.t, id, preparing)
	s.until(e.t, acked(start.GetCommandId()))
	s.phase(e.t, id, starting)
	startedAt := time.Now()
	s.phase(e.t, id, ready)
	e.t.Logf("start command to STARTING (image, source download and extract, docker create and start): %s; STARTING to READY (supervisor and %d runners loaded): %s",
		startedAt.Sub(began), slots, time.Since(startedAt))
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

	failed := e.task(id, `{"args": ["nope"]}`)
	failure := e.completion(failed).GetFailure()
	if failure.GetKind() != hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_USER_ERROR || failure.GetError().GetType() != "ValueError" {
		t.Fatalf("failure %v", failure)
	}

	e.completion(e.task(id, `{"args": ["orphan"]}`))
	testkit.Eventually(e.t, "the orphan is reaped", func() bool {
		return result(t, e.completion(e.task(id, `{"args": ["zombies"]}`))) == "0"
	})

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
	s.until(t, acked("again"))
}

func TestAgentCancelsAndRecoversSlots(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	s := e.session()
	id := e.startReady(s, 1)

	hung := e.task(id, `{"args": ["hang"]}`)
	testkit.Eventually(e.t, "hung attempt logs its output", func() bool { return strings.Contains(e.server.output(hung), "hanging") })
	cancelled := time.Now()
	s.send(t, cancelCommand(id, hung))
	next := e.task(id, `{"args": ["total", [1, 2]]}`)
	if got := result(t, e.completion(next)); got != "3" {
		t.Fatalf("after cancel %q", got)
	}
	t.Logf("cancel to next completion on the restarted slot: %s", time.Since(cancelled))

	crashed := e.task(id, `{"args": ["crash"]}`)
	failure := e.completion(crashed).GetFailure()
	if failure.GetKind() != hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_CRASHED {
		t.Fatalf("crash %v", failure)
	}
	if got := result(t, e.completion(e.task(id, `{"args": ["total", [5]]}`))); got != "5" {
		t.Fatalf("after crash %q", got)
	}

	early := uuid.NewString()
	cancel := cancelCommand(id, early)
	s.send(t, cancel)
	s.until(t, acked(cancel.GetCommandId()))
	e.server.enqueue(id, &hostproto.ClaimedTask{
		TaskId: uuid.NewString(), AttemptId: early, AttemptNumber: 1,
		InputEncoding: hostproto.PayloadEncoding_PAYLOAD_ENCODING_JSON, Input: []byte(`{"args": ["total", [1]]}`),
	})
	if got := result(t, e.completion(e.task(id, `{"args": ["total", [2]]}`))); got != "2" {
		t.Fatalf("after an attempt cancelled before its claim %q", got)
	}
}

func TestAgentAppliesLogBackpressure(t *testing.T) {
	t.Parallel()
	// Lines of 1 KiB: more than the supervisor and the agent hold together,
	// and a backlog of twice the agent's buffer before the server takes any.
	const lines, backlog = 8192, 2 * logBufferBytes >> 10
	e := newEnv(t)
	e.source = serveSource(t, "testdata/gated")
	e.startAgent()
	s := e.session()
	id := e.startReady(s, 1)

	gate := e.server.gateLogs()
	began := time.Now()
	attempt := e.task(id, fmt.Sprintf(`{"args": ["flood", %d, %d, "printed"]}`, lines, backlog))
	testkit.Eventually(t, "the attempt prints its backlog", func() bool {
		_, err := os.Stat(filepath.Join(e.workspace(id), "printed"))
		return err == nil
	})
	if out := e.server.output(attempt); out != "" {
		t.Fatalf("the server took %d bytes of output through a closed gate", len(out))
	}
	close(gate)
	if got := result(t, e.completion(attempt)); got != strconv.Itoa(lines) {
		t.Fatalf("result %q", got)
	}
	output := strings.Split(strings.TrimSuffix(e.server.output(attempt), "\n"), "\n")
	if len(output) != lines {
		t.Fatalf("got %d of %d lines", len(output), lines)
	}
	for i, line := range output {
		if !strings.HasPrefix(line, fmt.Sprintf("%08d", i)) || len(line) != 1023 {
			t.Fatalf("line %d is %.20q (%d bytes)", i, line, len(line))
		}
	}
	t.Logf("8 MiB of output behind a server that held the first batch: %s", time.Since(began))
}

func TestAgentReportsLoadAndStartFailures(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	s := e.session()

	broken := e.startCommand("broken:handle", 2)
	s.send(t, broken)
	report := s.phase(t, broken.GetStart().GetContainerId(), exited)
	exit := report.GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_LOAD_ERROR || exit.GetError().GetType() != "RuntimeError" ||
		!strings.Contains(exit.GetError().GetTraceback(), "broken.py") {
		t.Fatalf("load error exit %v", exit)
	}

	corrupt := e.startCommand("app:handle", 1)
	corrupt.GetStart().Source = &hostproto.Source{Sha256: strings.Repeat("0", 64), Url: e.source.GetUrl()}
	s.send(t, corrupt)
	exit = s.phase(t, corrupt.GetStart().GetContainerId(), exited).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED || !strings.Contains(exit.GetMessage(), "digest mismatch") {
		t.Fatalf("start failure exit %v", exit)
	}

	ungranted := e.startCommand("app:handle", 1)
	ungranted.GetStart().Image = copies[ungrantedImage]
	ungranted.GetStart().Layers = nil
	if _, err := e.docker.ImageRemove(t.Context(), copies[ungrantedImage], client.ImageRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		t.Fatal(err)
	}
	s.send(t, ungranted)
	exit = s.phase(t, ungranted.GetStart().GetContainerId(), exited).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED {
		t.Fatalf("a start without layer grants exits %v", exit)
	}
	testkit.Eventually(e.t, "failed containers are removed", func() bool { return e.containers() == 0 })
}

func TestAgentAdoptsRunningContainersAfterRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.source = serveSource(t, "testdata/gated")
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

	inHello := func(s *serverSession, container string) *hostproto.ContainerReport {
		for _, r := range s.hello.GetContainers() {
			if r.GetContainerId() == container {
				return r
			}
		}
		return nil
	}
	restarted := time.Now()
	e.startAgent()
	s = e.session()
	report := inHello(s, id)
	if len(s.hello.GetContainers()) != 2 || report == nil || report.GetPhase() == exited {
		t.Fatalf("hello after restart %v", s.hello.GetContainers())
	}
	if report.GetPhase() != ready {
		report = s.phase(t, id, ready)
	}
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

	s.adoptedReady(t, pod)
	if listing := e.server.data.forward(t, portHead(pod, 8000, "/"), ""); listing.status != http.StatusOK || !strings.Contains(listing.body, "app.py") {
		t.Fatalf("port 8000 after adoption: %+v", listing)
	}
	head := controlHead(pod, http.MethodGet, "/ssh")
	head.GetControl().Headers = []*hostproto.Header{{Name: "Connection", Value: "Upgrade"}, {Name: "Upgrade", Value: supervisor.TunnelProtocol}}
	m, err := e.server.data.tunnel(t, head).stream.Recv()
	if err != nil || !strings.HasPrefix(string(m.GetData()), "SSH-2.0-") {
		t.Fatalf("SSH tunnel after adoption: %v %v", m, err)
	}

	e.grpc.Stop()
	stopped := time.Now()
	e.grpc, _ = e.server.serve(t, e.address)
	s = e.session()
	t.Logf("server restart to new session: %s", time.Since(stopped))
	if report := inHello(s, id); report.GetPhase() != ready {
		t.Fatalf("hello after the server restarted %v", s.hello.GetContainers())
	}
	if got := result(t, e.completion(e.task(id, `{"args": ["wait", "release"]}`))); got != `"released"` {
		t.Fatalf("after the server restarted %q", got)
	}
}
