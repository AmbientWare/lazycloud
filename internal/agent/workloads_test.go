//go:build hostruntime

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestNonRootContainerUsersCreateTheirSupervisorSockets(t *testing.T) {
	t.Parallel()
	_, c := newForwardingAgent(t)
	l, err := listenLink(t.Context(), c, c.linkDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.close(time.Second) })
	out, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--runtime", imagefstest.OCIRuntime(), "--user", "65534:65534", "--label", "lazycloud.agent="+c.id,
		"-v", c.linkDir()+":"+containerLinkDir, copies[testImage], "python3", "-c",
		"import socket; s = socket.socket(socket.AF_UNIX); s.bind('"+containerControlSocket+"'); print('bound')").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "bound") {
		t.Fatalf("a non-root container user could not create its socket: %v: %s", err, out)
	}
}

func (e *env) podCommand(pod *hostproto.PodWorkload) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Start{Start: &hostproto.StartContainer{
		ContainerId: uuid.NewString(),
		Image:       copies[testImage],
		Layers:      imageLayers[testImage],
		Source:      e.source,
		Resources:   &hostproto.Resources{CpuMillis: 1000, MemoryBytes: 256 << 20},
		Pod:         pod,
		Environment: map[string]string{"PYTHONDONTWRITEBYTECODE": "1"},
	}}}
}

func TestPodServesItsPortAndControlAPI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000}})
	id := start.GetStart().GetContainerId()
	began := time.Now()
	session.send(t, start)
	session.until(t, time.Minute, func(m *hostproto.HostMessage) bool {
		r := m.GetContainer()
		return r.GetContainerId() == id && r.GetPhase() == hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING &&
			len(r.GetStartup()) == 1 && r.GetStartup()[0].GetKind() == hostproto.StartupStageKind_STARTUP_STAGE_KIND_IMAGE
	})
	ready := session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	t.Logf("pod ready after %s; stages %v", time.Since(began), ready.GetStartup())

	listing := e.server.data.forward(t, portHead(id, 8000, "/"), "")
	if listing.status != http.StatusOK || !strings.Contains(listing.body, "app.py") {
		t.Fatalf("port 8000: %+v", listing)
	}
	files := e.server.data.forward(t, controlHead(id, http.MethodGet, "/files?path=/workspace"), "")
	if files.status != http.StatusOK || !strings.Contains(files.body, "app.py") {
		t.Fatalf("control files: %+v", files)
	}
	processes := e.server.data.forward(t, controlHead(id, http.MethodGet, "/processes"), "")
	if processes.status != http.StatusOK {
		t.Fatalf("control processes: %+v", processes)
	}
	refused := e.server.data.forward(t, portHead(id, 8001, "/"), "")
	if refused.err.GetKind() != hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING {
		t.Fatalf("closed port: %+v", refused)
	}
	session.send(t, stopCommand(id, 5))
	exit := session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_STOPPED {
		t.Fatalf("stopped pod exit %v", exit)
	}
}

func TestPodCommandExitReportsItsCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	failing := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", "echo pod says bye; exit 7"}})
	imageOwn := e.podCommand(&hostproto.PodWorkload{})
	session.send(t, failing)
	session.send(t, imageOwn)
	want := map[string]int32{failing.GetStart().GetContainerId(): 7, imageOwn.GetStart().GetContainerId(): 0}
	exits := map[string]*hostproto.ContainerExit{}
	session.until(t, 120*time.Second, func(m *hostproto.HostMessage) bool {
		r := m.GetContainer()
		if _, ok := want[r.GetContainerId()]; ok && r.GetPhase() == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
			exits[r.GetContainerId()] = r.GetExit()
		}
		return len(exits) == len(want)
	})
	for id, code := range want {
		if exit := exits[id]; exit.GetReason() != hostproto.ExitReason_EXIT_REASON_EXITED || exit.GetExitCode() != code {
			t.Fatalf("pod %s exit %v, want EXITED with %d", id, exit, code)
		}
	}
	waitLog(t, e.server, failing.GetStart().GetContainerId(), "pod says bye")
}

func TestContainersNameTheirWorkspace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", "echo ws=$WORKSPACE_NAME sdk=$LAZYCLOUD_WORKSPACE"}})
	start.GetStart().Workspace = "acme"
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	waitLog(t, e.server, id, "ws=acme sdk=acme")
}

func TestNetworkPolicyBlocksEgressUntilAllowed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	target := startTargetServer(t, e.id)

	probe := fmt.Sprintf(`import socket, time
while True:
    try:
        socket.create_connection((%q, 80), timeout=1).close()
        print("reach open", flush=True)
    except OSError:
        print("reach blocked", flush=True)
    time.sleep(0.3)
`, target)
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", probe}, Network: &hostproto.NetworkPolicy{Block: true}})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, id, "reach blocked")
	if strings.Contains(e.server.containerLog(id), "reach open") {
		t.Fatal("the pod reached the network before its policy applied")
	}
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Network{Network: &hostproto.UpdateNetwork{
		ContainerId: id, Policy: &hostproto.NetworkPolicy{Allow: []string{target + "/32"}}, Version: 1,
	}}})
	session.until(t, 30*time.Second, func(m *hostproto.HostMessage) bool {
		r := m.GetContainer()
		return r.GetContainerId() == id && r.GetNetworkVersion() == 1 && r.GetNetworkError() == ""
	})
	waitLog(t, e.server, id, "reach open")
	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Network{Network: &hostproto.UpdateNetwork{
		ContainerId: id, Policy: &hostproto.NetworkPolicy{Block: true},
	}}})
}

func TestAdoptedPodKeepsItsConfiguration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.startAgent()
	session := e.session()
	hostKey, _ := sshKey(t)
	_, authority := sshKey(t)
	start := e.podCommand(&hostproto.PodWorkload{
		Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000},
		Ssh: &hostproto.SshServer{HostKey: hostKey, UserAuthority: string(authority)},
	})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	labels, err := exec.CommandContext(t.Context(), "docker", "inspect", "-f", "{{json .Config.Labels}}", "lazycloud-"+id).Output()
	if err != nil || strings.Contains(string(labels), "PRIVATE KEY") || !strings.Contains(string(labels), labelPod) {
		t.Fatalf("pod labels %s: %v", labels, err)
	}
	first.stop()

	e.startAgent()
	session = e.session()
	session.adoptedReady(t, id)
	if listing := e.server.data.forward(t, portHead(id, 8000, "/"), ""); listing.status != http.StatusOK || !strings.Contains(listing.body, "app.py") {
		t.Fatalf("port 8000 after adoption: %+v", listing)
	}
	head := controlHead(id, http.MethodGet, "/ssh")
	head.GetControl().Headers = []*hostproto.Header{{Name: "Connection", Value: "Upgrade"}, {Name: "Upgrade", Value: supervisor.TunnelProtocol}}
	call := e.server.data.tunnel(t, head)
	m, err := call.stream.Recv()
	if err != nil || !strings.HasPrefix(string(m.GetData()), "SSH-2.0-") {
		t.Fatalf("SSH tunnel after adoption: %v %v", m, err)
	}
}

func TestCheckpointablePodsShareTheirHoldersNetwork(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.startAgent()
	session := e.session()
	target := startTargetServer(t, e.id)
	probe := fmt.Sprintf(`import socket, time
while True:
    try:
        socket.create_connection((%q, 80), timeout=1).close()
        print("reach open", flush=True)
    except OSError:
        print("reach blocked", flush=True)
    time.sleep(0.3)
`, target)
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", probe}, Network: &hostproto.NetworkPolicy{Block: true}})
	start.GetStart().Checkpointable = true
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, id, "reach blocked")
	if strings.Contains(e.server.containerLog(id), "reach open") {
		t.Fatal("the pod reached the network before its policy applied")
	}
	holder, err := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id+"-net", client.ContainerInspectOptions{})
	if err != nil || !holder.Container.State.Running {
		t.Fatalf("network holder %+v: %v", holder.Container.State, err)
	}
	pod, err := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id, client.ContainerInspectOptions{})
	if err != nil || string(pod.Container.HostConfig.NetworkMode) != "container:"+holder.Container.ID {
		t.Fatalf("pod network %q: %v", pod.Container.HostConfig.NetworkMode, err)
	}
	topology, err := detectTopology(cpuRoot)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(topology.VCPUs(testHostCPUMillis)) * 1_000_000; pod.Container.HostConfig.NanoCPUs != want {
		t.Fatalf("pod CPU quota %d, want %d for %d threads on %d cores", pod.Container.HostConfig.NanoCPUs, want, topology.Threads, topology.Cores)
	}

	first.stop()
	e.startAgent()
	session = e.session()
	session.adoptedReady(t, id)
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Network{Network: &hostproto.UpdateNetwork{
		ContainerId: id, Policy: &hostproto.NetworkPolicy{Allow: []string{target + "/32"}}, Version: 1,
	}}})
	waitLog(t, e.server, id, "reach open")

	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	testkit.Eventually(e.t, "the pod and its holder are removed", func() bool {
		_, podErr := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id, client.ContainerInspectOptions{})
		_, holderErr := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id+"-net", client.ContainerInspectOptions{})
		return cerrdefs.IsNotFound(podErr) && cerrdefs.IsNotFound(holderErr)
	})
}

func sshKey(t *testing.T) (private, public []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key")
	if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	private, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	public, err = os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return private, public
}

const testDockerImage = "docker.io/library/docker:28.5.1-dind@sha256:ea9d20492ca1caaaba78e68453433895d256173c79281756e88b745647fcbcfd"

func TestDockerPodsNeedPrivilegeAllowedAndNoPolicy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent(func(c *Config) { c.OCIRuntime = "runc" })
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"docker", "info"}})
	start.GetStart().Docker = true
	session.send(t, start)
	exit := session.phase(t, start.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED || !strings.Contains(exit.GetMessage(), "allow-privileged-docker") {
		t.Fatalf("docker pod on runc exit %v", exit)
	}

	allowed := newEnv(t)
	allowed.startAgent(func(c *Config) { c.AllowPrivilegedDocker = true })
	session = allowed.session()
	start = allowed.podCommand(&hostproto.PodWorkload{Command: []string{"docker", "info"}, Network: &hostproto.NetworkPolicy{Block: true}})
	start.GetStart().Docker = true
	session.send(t, start)
	exit = session.phase(t, start.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED || !strings.Contains(exit.GetMessage(), "bypass the policy") {
		t.Fatalf("docker pod with a policy exit %v", exit)
	}
}

func TestDockerPodRunsADaemon(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent(func(c *Config) { c.AllowPrivilegedDocker = true })
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"docker", "info", "--format", "daemon {{.ServerVersion}}"}})
	withImage(start, testDockerImage)
	start.GetStart().Docker = true
	start.GetStart().Source = nil
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	exit := session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_EXITED || exit.GetExitCode() != 0 {
		t.Fatalf("docker pod exit %v; log %q", exit, e.server.containerLog(id))
	}
	waitLog(t, e.server, id, "daemon 28.5.1")
}

func startTargetServer(t *testing.T, label string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "docker", "run", "-d", "--rm", "--label", "lazycloud.agent="+label,
		copies[platformimages.Mount], "httpd", "-f", "-p", "80").Output()
	if err != nil {
		t.Fatalf("start target: %v", imagefstest.WithStderr(err))
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "rm", "-f", id).Run() })
	ip, err := exec.CommandContext(t.Context(), "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", id).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ip))
}

func waitLog(t *testing.T, s *hostServer, container, text string) {
	t.Helper()
	testkit.Eventually(t, fmt.Sprintf("%q appears in the container log", text), func() bool {
		return strings.Contains(s.containerLog(container), text)
	})
}

func TestSnapshotWithoutCheckpointSupportIsUnsupported(t *testing.T) {
	t.Parallel()
	if imagefstest.OCIRuntime() != "runc" {
		t.Skip("this runtime checkpoints")
	}
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", "sleep 1; exec python3 -m http.server 8000"}})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	uploads := make(chan struct{}, 2)
	store := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { uploads <- struct{}{} }))
	t.Cleanup(store.Close)
	snapshot := func(probe *hostproto.ReadinessProbe) *hostproto.CompleteSnapshotRequest {
		t.Helper()
		snapshotID := uuid.NewString()
		session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Snapshot{Snapshot: &hostproto.SnapshotContainer{
			ContainerId: id, SnapshotId: snapshotID, UploadUrl: store.URL + "/snapshot", Deadline: timestamppb.New(time.Now().Add(time.Minute)), Ready: probe,
		}}})
		select {
		case r := <-e.server.snapshots:
			if r.GetSnapshotId() != snapshotID {
				t.Fatalf("snapshot outcome %v", r)
			}
			if _, err := os.Stat(filepath.Join(e.stateDir, "snapshots", snapshotID)); !os.IsNotExist(err) {
				t.Fatalf("the snapshot directory remains: %v", err)
			}
			return r
		case <-time.After(60 * time.Second):
			t.Fatal("no snapshot outcome")
			return nil
		}
	}
	began := time.Now()
	r := snapshot(&hostproto.ReadinessProbe{Path: "/", Port: 8000, TimeoutSeconds: 30, IntervalSeconds: 0.2})
	if !r.GetUnsupported() {
		t.Fatalf("snapshot outcome %v", r)
	}
	t.Logf("probe and checkpoint attempt took %s", time.Since(began))
	r = snapshot(&hostproto.ReadinessProbe{Path: "/", Port: 8001, TimeoutSeconds: 1, IntervalSeconds: 0.2})
	if r.GetUnsupported() || !strings.Contains(r.GetFailure(), "not ready") {
		t.Fatalf("snapshot of an unready container %v", r)
	}
	select {
	case <-uploads:
		t.Fatal("a failed snapshot uploaded something")
	default:
	}
	if listing := e.server.data.forward(t, portHead(id, 8000, "/"), ""); listing.status != http.StatusOK {
		t.Fatalf("the pod stopped serving after the snapshot: %+v", listing)
	}
}

func countingPod(target string) []string {
	return []string{"python3", "-c", fmt.Sprintf(`import http.server, socket, threading, time
threading.Thread(target=http.server.HTTPServer(("", 8000), http.server.SimpleHTTPRequestHandler).serve_forever, daemon=True).start()
n = 0
while True:
    n += 1
    try:
        socket.create_connection((%q, 80), timeout=1).close()
        print("count", n, "open", flush=True)
    except OSError:
        print("count", n, "blocked", flush=True)
    time.sleep(0.2)
`, target)}
}

func lastCount(log string) int {
	high := 0
	for _, line := range strings.Split(log, "\n") {
		var n int
		var state string
		if _, err := fmt.Sscanf(line, "count %d %s", &n, &state); err == nil && n > high {
			high = n
		}
	}
	return high
}

func TestSnapshotUnderRunscRestoresARunningPod(t *testing.T) {
	t.Parallel()
	if imagefstest.OCIRuntime() != "runsc" {
		t.Skip("needs LAZYCLOUD_TEST_OCI_RUNTIME=runsc")
	}
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	target := startTargetServer(t, e.id)
	start := e.podCommand(&hostproto.PodWorkload{Command: countingPod(target), Ports: []int32{8000}})
	start.GetStart().Checkpointable = true
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, id, "count 5 open")
	var stored atomic.Pointer[[]byte]
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			stored.Store(&body)
			return
		}
		if body := stored.Load(); body != nil {
			_, _ = w.Write(*body)
		}
	}))
	t.Cleanup(store.Close)

	snapshotID := uuid.NewString()
	began := time.Now()
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Snapshot{Snapshot: &hostproto.SnapshotContainer{
		ContainerId: id, SnapshotId: snapshotID, UploadUrl: store.URL, Deadline: timestamppb.New(time.Now().Add(time.Minute)),
		Ready: &hostproto.ReadinessProbe{Path: "/", Port: 8000, TimeoutSeconds: 30, IntervalSeconds: 0.2},
	}}})
	var r *hostproto.CompleteSnapshotRequest
	select {
	case r = <-e.server.snapshots:
	case <-time.After(time.Minute):
		t.Fatal("no snapshot outcome")
	}
	atSnapshot := lastCount(e.server.containerLog(id))
	body := stored.Load()
	if r.GetFailure() != "" || body == nil || int64(len(*body)) != r.GetSizeBytes() {
		t.Fatalf("snapshot outcome %v", r)
	}
	sum := sha256.Sum256(*body)
	if hex.EncodeToString(sum[:]) != r.GetSha256() {
		t.Fatal("the uploaded snapshot does not match its digest")
	}
	t.Logf("checkpoint of %d bytes uploaded in %s", r.GetSizeBytes(), time.Since(began))

	testkit.Eventually(t, "the control API and port serve after the snapshot", func() bool {
		files := e.server.data.forward(t, controlHead(id, http.MethodGet, "/files?path=/workspace"), "")
		port := e.server.data.forward(t, portHead(id, 8000, "/"), "")
		return files.status == http.StatusOK && port.status == http.StatusOK
	})
	t.Logf("serving again %s after the snapshot began", time.Since(began))

	for range 2 {
		restored := e.podCommand(&hostproto.PodWorkload{Command: countingPod(target), Ports: []int32{8000}, Network: &hostproto.NetworkPolicy{Block: true}})
		restored.GetStart().Checkpointable = true
		restored.GetStart().Restore = &hostproto.SnapshotRestore{SnapshotId: snapshotID, Url: store.URL, Sha256: r.GetSha256()}
		restoredID := restored.GetStart().GetContainerId()
		began = time.Now()
		session.send(t, restored)
		ready := session.phase(t, restoredID, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
		if ready.GetRestoreFailed() != "" {
			t.Fatalf("restore report %v", ready)
		}
		t.Logf("restored to ready in %s", time.Since(began))
		waitLog(t, e.server, restoredID, "blocked")
		log := e.server.containerLog(restoredID)
		low := 0
		for _, line := range strings.Split(log, "\n") {
			var n int
			var state string
			if _, err := fmt.Sscanf(line, "count %d %s", &n, &state); err != nil {
				continue
			}
			if low == 0 || n < low {
				low = n
			}
			if n > atSnapshot && state != "blocked" {
				t.Fatalf("the restored pod reached the network past its policy: %q", line)
			}
		}
		if low <= 1 {
			t.Fatalf("the restored pod started counting over: %q", log)
		}
		if port := e.server.data.forward(t, portHead(restoredID, 8000, "/"), ""); port.status != http.StatusOK {
			t.Fatalf("the restored pod does not serve: %+v", port)
		}
	}
}

func TestFailedRestoreStartsColdOnlyForAutomaticSnapshots(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	archive := tarOf(t, map[string]string{"inventory.img": "not a checkpoint"})
	sum := sha256.Sum256(archive)
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	t.Cleanup(store.Close)
	restore := func(automatic bool) *hostproto.SnapshotRestore {
		return &hostproto.SnapshotRestore{SnapshotId: uuid.NewString(), Url: store.URL, Sha256: hex.EncodeToString(sum[:]), Automatic: automatic}
	}

	automatic := e.startCommand("app:handle", 1)
	automatic.GetStart().Checkpointable = true
	automatic.GetStart().Restore = restore(true)
	session.send(t, automatic)
	ready := session.phase(t, automatic.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	if ready.GetRestoreFailed() != automatic.GetStart().GetRestore().GetSnapshotId() {
		t.Fatalf("cold start report %v", ready)
	}
	attempt := e.task(automatic.GetStart().GetContainerId(), `{"args": ["sleep", 0]}`)
	if r := e.completion(attempt); r.GetSuccess() == nil {
		t.Fatalf("the cold container did not run: %v", r)
	}

	requested := e.startCommand("app:handle", 1)
	requested.GetStart().Checkpointable = true
	requested.GetStart().Restore = restore(false)
	session.send(t, requested)
	exit := session.phase(t, requested.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED || !strings.Contains(exit.GetMessage(), "restore snapshot") {
		t.Fatalf("failed restore exit %v", exit)
	}

	corrupt := e.startCommand("app:handle", 1)
	corrupt.GetStart().Checkpointable = true
	corrupt.GetStart().Restore = restore(false)
	corrupt.GetStart().Restore.Sha256 = strings.Repeat("0", 64)
	session.send(t, corrupt)
	exit = session.phase(t, corrupt.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if !strings.Contains(exit.GetMessage(), "digest mismatch") {
		t.Fatalf("corrupt snapshot exit %v", exit)
	}
}

func TestPublishFilesystemPushesAnImage(t *testing.T) {
	t.Parallel()
	registry := startTestRegistry(t)
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", "echo published > /tmp/proof && exec sleep 600"}})
	start.GetStart().Image = readableImage(t, e.id)
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	requestID := uuid.NewString()
	repository := registry + "/lazycloud/filesystems"
	began := time.Now()
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_PublishFilesystem{PublishFilesystem: &hostproto.PublishFilesystem{
		ContainerId: id, RequestId: requestID, Repository: repository, InsecureRegistry: true, Deadline: timestamppb.New(time.Now().Add(5 * time.Minute)),
	}}})
	var result *hostproto.CompleteFilesystemImageRequest
	select {
	case result = <-e.server.filesystems:
	case <-time.After(5 * time.Minute):
		t.Fatal("no filesystem outcome")
	}
	if result.GetFailure() != "" || !strings.HasPrefix(result.GetReference(), repository+"@sha256:") || result.GetArchitecture() == "" {
		t.Fatalf("filesystem outcome %v", result)
	}
	t.Logf("published %s in %s", result.GetReference(), time.Since(began))
	if out, err := exec.CommandContext(t.Context(), "docker", "image", "inspect", repository+":fs-"+requestID).CombinedOutput(); err == nil {
		t.Fatalf("the local image remains: %s", out)
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "rmi", "-f", result.GetReference()).Run()
	})
	out, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--label", "lazycloud.agent="+e.id, result.GetReference(), "cat", "/tmp/proof").Output()
	if err != nil || strings.TrimSpace(string(out)) != "published" {
		t.Fatalf("run the published image: %v: %s", err, out)
	}
	config, err := exec.CommandContext(t.Context(), "docker", "image", "inspect", "-f", "{{json .Config.Cmd}} {{.Config.WorkingDir}}", result.GetReference()).Output()
	if err != nil || !strings.Contains(string(config), `["sh"] /srv`) {
		t.Fatalf("published image config %s: %v", config, err)
	}
}

func readableImage(t *testing.T, label string) string {
	t.Helper()
	tag := "lazycloud-agent-test-fs:" + uuid.NewString()[:8]
	build := exec.CommandContext(t.Context(), "docker", "build", "-q", "--label", "lazycloud.agent="+label, "-t", tag, "-")
	build.Stdin = strings.NewReader("FROM " + copies[platformimages.Mount] + "\nRUN chmod a+r /etc/shadow && chmod a+rx /root && mkdir -p /srv\nWORKDIR /srv\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build test image: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "rmi", "-f", tag).Run() })
	return tag
}

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var b strings.Builder
	if err := tarDir(&b, dir); err != nil {
		t.Fatal(err)
	}
	return []byte(b.String())
}
