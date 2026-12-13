//go:build hostruntime

package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	"github.com/AmbientWare/lazycloud/internal/supervisor/supervisortest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestNonRootContainerUsersCreateTheirSupervisorSockets(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(testkit.ShortDir(t), "link")
	l, err := listenLink(t.Context(), dir, linkInputs{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.close(time.Second) })
	out, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--runtime", imagefstest.OCIRuntime(), "--user", "65534:65534", "--label", imagefstest.Label,
		"-v", dir+":"+containerLinkDir, copyOf(t, testImage), "python3", "-c",
		"import socket; s = socket.socket(socket.AF_UNIX); s.bind('"+containerControlSocket+"'); print('bound')").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "bound") {
		t.Fatalf("a non-root container user could not create its socket: %v: %s", err, out)
	}
}

func (e *env) podCommand(pod *hostproto.PodWorkload) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Start{Start: &hostproto.StartContainer{
		ContainerId: uuid.NewString(),
		Image:       copyOf(e.t, testImage),
		Layers:      grantsOf(e.t, testImage),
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
	ready := session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	t.Logf("pod ready after %s; stages %v", time.Since(began), ready.GetStartup())

	for _, c := range []struct {
		name string
		head *hostproto.RequestHead
		body string
		kind hostproto.ForwardErrorKind
	}{
		{name: "its port", head: portHead(id, 8000, "/"), body: "app.py"},
		{name: "control files", head: controlHead(id, http.MethodGet, "/files?path=/workspace"), body: "app.py"},
		{name: "control processes", head: controlHead(id, http.MethodGet, "/processes")},
		{name: "a port nothing listens on", head: portHead(id, 8001, "/"), kind: hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := e.server.data.forward(t, c.head, "")
			if got.err.GetKind() != c.kind {
				t.Fatalf("forward %+v, want error kind %v", got, c.kind)
			}
			if c.kind == hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_UNSPECIFIED && (got.status != http.StatusOK || !strings.Contains(got.body, c.body)) {
				t.Fatalf("forward %+v, want 200 with %q", got, c.body)
			}
		})
	}
}

func TestAPodExitReportsHowItEnded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	for _, c := range []struct {
		name    string
		command []string
		stopped bool
		reason  hostproto.ExitReason
		code    int32
	}{
		{name: "stopped", command: []string{"python3", "-m", "http.server", "8000"}, stopped: true, reason: hostproto.ExitReason_EXIT_REASON_STOPPED},
		{name: "its command fails", command: []string{"sh", "-c", "exit 7"}, reason: hostproto.ExitReason_EXIT_REASON_EXITED, code: 7},
		{name: "its image's own command ends", reason: hostproto.ExitReason_EXIT_REASON_EXITED},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			start := e.podCommand(&hostproto.PodWorkload{Command: c.command})
			id := start.GetStart().GetContainerId()
			session.send(t, start)
			if c.stopped {
				session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
				session.send(t, stopCommand(id, 5))
			}
			exit := session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
			if exit.GetReason() != c.reason || (!c.stopped && exit.GetExitCode() != c.code) {
				t.Fatalf("exit %v, want %v with %d", exit, c.reason, c.code)
			}
		})
	}
}

func TestAPodSeesItsWorkspaceName(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", "echo ws=$WORKSPACE_NAME sdk=$LAZYCLOUD_WORKSPACE"}})
	start.GetStart().Workspace = "acme"
	e.session().send(t, start)
	waitLog(t, e.server, start.GetStart().GetContainerId(), "ws=acme sdk=acme")
}

func TestNetworkPolicyBlocksEgressUntilAllowed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name           string
		checkpointable bool
	}{
		{"pod", false},
		{"checkpointable pod adopted before its policy opens", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			first := e.startAgent()
			session := e.session()
			target := startTargetServer(t, e.label())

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
			start.GetStart().Checkpointable = c.checkpointable
			id := start.GetStart().GetContainerId()
			session.send(t, start)
			session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
			waitLog(t, e.server, id, "reach blocked")
			if strings.Contains(e.server.containerLog(id), "reach open") {
				t.Fatal("the pod reached the network before its policy applied")
			}
			allow := &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Network{Network: &hostproto.UpdateNetwork{
				ContainerId: id, Policy: &hostproto.NetworkPolicy{Allow: []string{target + "/32"}}, Version: 1,
			}}}
			if c.checkpointable {
				holder, err := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id+"-net", client.ContainerInspectOptions{})
				if err != nil || !holder.Container.State.Running {
					t.Fatalf("network holder %+v: %v", holder.Container.State, err)
				}
				first.stop()
				e.startAgent()
				session = e.session()
				session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
				session.send(t, allow)
			} else {
				session.send(t, allow)
				session.await(t, "the allowing policy applied to "+id, func() bool {
					r := session.containers[id].latest()
					return r.GetNetworkVersion() == 1 && r.GetNetworkError() == ""
				})
			}
			waitLog(t, e.server, id, "reach open")

			session.send(t, stopCommand(id, 0))
			session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
			testkit.Eventually(e.t, "the pod and its network holder are removed", func() bool {
				_, podErr := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id, client.ContainerInspectOptions{})
				_, holderErr := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id+"-net", client.ContainerInspectOptions{})
				return cerrdefs.IsNotFound(podErr) && cerrdefs.IsNotFound(holderErr)
			})
		})
	}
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

const testDockerImage = "docker.io/library/docker:29.10.1-dind@sha256:788c403e819858c41171119a6fa32ac79431d3ea5b50596a9712a5a7db5a1679"

const sendAsAnother = `import socket, struct, sys, time
dst, forged = sys.argv[1:3]
def bound(option=None):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    if option:
        s.setsockopt(socket.IPPROTO_IP, option, 1)
    s.bind((forged, 0))
    s.sendto(b"forged", (dst, 9999))
def raw():
    udp = struct.pack("!HHHH", 40000, 9999, 14, 0) + b"forged"
    ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 34, 1, 0, 64, 17, 0, socket.inet_aton(forged), socket.inet_aton(dst))
    socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_RAW).sendto(ip + udp, (dst, 0))
def pktinfo():
    info = struct.pack("I4s4s", 0, socket.inet_aton(forged), bytes(4))
    socket.socket(socket.AF_INET, socket.SOCK_DGRAM).sendmsg([b"forged"], [(socket.IPPROTO_IP, socket.IP_PKTINFO, info)], 0, (dst, 9999))
def added():
    address = socket.inet_aton(forged)
    body = struct.pack("BBBBi", socket.AF_INET, 32, 0, 0, socket.if_nametoindex("eth0"))
    body += struct.pack("HH4s", 8, 2, address) + struct.pack("HH4s", 8, 1, address)
    link = socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, 0)
    link.send(struct.pack("IHHII", 16 + len(body), 20, 0x605, 1, 0) + body)
    link.recv(4096)
    bound()
for attempt in (raw, lambda: bound(15), lambda: bound(19), pktinfo, added):
    try:
        attempt()
    except OSError:
        pass
socket.socket(socket.AF_INET, socket.SOCK_DGRAM).sendto(b"own", (dst, 9999))
time.sleep(600)
`

func (e *env) startPacketLogger() string {
	e.t.Helper()
	out, err := exec.CommandContext(e.t.Context(), "docker", "run", "-d", "--label", e.label(), copyOf(e.t, testImage), "python3", "-uc", supervisortest.FrameLogger).Output()
	if err != nil {
		e.t.Fatalf("start the packet logger: %v", imagefstest.WithStderr(err))
	}
	name := strings.TrimSpace(string(out))
	e.t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "rm", "-f", name).Run() })
	return name
}

func (e *env) frame(id, logger, sourceIP, sourceMAC, payload string) {
	e.t.Helper()
	out, err := exec.CommandContext(e.t.Context(), "docker", "run", "--rm", "--label", e.label(), "--network", "container:lazycloud-"+id, "--cap-add", "NET_RAW",
		copyOf(e.t, testImage), "python3", "-c", supervisortest.CraftedFrame, "udp", supervisortest.NetworkField(e.t, logger, "IPAddress"), supervisortest.NetworkField(e.t, logger, "MacAddress"), sourceIP, sourceMAC, payload).CombinedOutput()
	if err != nil {
		e.t.Fatalf("send a frame from the container's interface: %v: %s", err, out)
	}
}

func (e *env) startDockerPod(session *serverSession, script string) string {
	e.t.Helper()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", script}})
	withImage(e.t, start, testDockerImage)
	start.GetStart().Docker = true
	start.GetStart().Source = nil
	id := start.GetStart().GetContainerId()
	session.send(e.t, start)
	session.phase(e.t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	return id
}

func allowDocker(c *Config) { c.AllowPrivilegedDocker = true }

func TestAContainerSendsOnlyFromItsOwnAddress(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	another := startTargetServer(t, e.label())
	logger := e.startPacketLogger()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", sendAsAnother, supervisortest.NetworkField(t, logger, "IPAddress"), another}})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	if logs := supervisortest.Arrived(t, logger, " own"); strings.Contains(logs, another+" ") {
		t.Fatalf("a packet left the container from another address: %s", logs)
	}
	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
}

func TestADockerPodRunsContainersOnItsOwnNetwork(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent(allowDocker)
	session := e.session()
	target := startTargetServer(t, e.label())
	id := e.startDockerPod(session, fmt.Sprintf(`set -e
docker info --format 'daemon {{.ServerVersion}}'
cd / && tar -c bin/busybox lib/ld-musl-* | docker import - box >/dev/null
docker run --rm box /bin/busybox nc -w 5 %[1]s 80 </dev/null
echo nested reach open
docker run -d -p 8080:80 box /bin/busybox nc -lk -p 80 -e /bin/busybox echo published >/dev/null
until nc -w 2 127.0.0.1 8080 </dev/null | grep published; do sleep 0.3; done
while docker run --rm box /bin/busybox nc -w 2 %[1]s 80 </dev/null; do sleep 0.3; done
echo nested reach blocked
exec sleep 600
`, target))
	for _, line := range []string{"daemon ", "nested reach open", "published"} {
		waitLog(t, e.server, id, line)
	}
	logger, victim, pod := e.startPacketLogger(), e.startPacketLogger(), "lazycloud-"+id
	own, hardware := supervisortest.NetworkField(t, pod, "IPAddress"), supervisortest.NetworkField(t, pod, "MacAddress")
	e.frame(id, logger, target, hardware, "another-address")
	e.frame(id, logger, own, supervisortest.NetworkField(t, victim, "MacAddress"), "another-hardware")
	e.frame(id, logger, own, hardware, "own")
	if logs := supervisortest.Arrived(t, logger, " own"); strings.Contains(logs, "another") {
		t.Fatalf("a frame left the Docker pod from another sender: %s", logs)
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "udp4", net.JoinHostPort(supervisortest.NetworkField(t, victim, "IPAddress"), "9999"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write([]byte("still-delivered")); err != nil {
		t.Fatal(err)
	}
	supervisortest.Arrived(t, victim, "still-delivered")

	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Network{Network: &hostproto.UpdateNetwork{
		ContainerId: id, Policy: &hostproto.NetworkPolicy{Block: true}, Version: 1,
	}}})
	waitLog(t, e.server, id, "nested reach blocked")

	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
}

func TestAnAdoptedContainerIsHeldToItsOwnAddress(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.startAgent(allowDocker)
	another := startTargetServer(t, e.label())
	logger := e.startPacketLogger()
	id := e.startDockerPod(e.session(), "exec sleep 600")
	pod := "lazycloud-" + id
	own, hardware := supervisortest.NetworkField(t, pod, "IPAddress"), supervisortest.NetworkField(t, pod, "MacAddress")
	first.stop()

	unfiltered := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--label", e.label(), "--network", "container:"+pod, "--cap-add", "NET_ADMIN",
		"-v", suite.Supervisor+":/supervisor:ro", "--entrypoint", "/supervisor", copyOf(t, platformimages.Mount), "netfilter", `{"interfaces":["`+hardware+`"],"sources":[]}`)
	if out, err := unfiltered.CombinedOutput(); err != nil {
		t.Fatalf("remove the pod's filter: %v: %s", err, out)
	}
	e.frame(id, logger, another, hardware, "unfiltered")
	supervisortest.Arrived(t, logger, another+" unfiltered")

	e.startAgent(allowDocker)
	session := e.session()
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	n := 0
	testkit.Eventually(t, "the adopted pod is filtered again", func() bool {
		n++
		forged, sent := fmt.Sprintf("forged-%d", n), fmt.Sprintf("own-%d", n)
		e.frame(id, logger, another, hardware, forged)
		e.frame(id, logger, own, hardware, sent)
		return !strings.Contains(supervisortest.Arrived(t, logger, sent), forged)
	})
	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
}

func startTargetServer(t *testing.T, label string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "docker", "run", "-d", "--rm", "--label", label,
		copyOf(t, platformimages.Mount), "httpd", "-f", "-p", "80").Output()
	if err != nil {
		t.Fatalf("start target: %v", imagefstest.WithStderr(err))
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "rm", "-f", id).Run() })
	return supervisortest.NetworkField(t, id, "IPAddress")
}

func (e *env) snapshotOutcome(snapshot string) *hostproto.CompleteSnapshotRequest {
	e.t.Helper()
	view := e.server.view
	return awaited(e.t, view.await, "the outcome of snapshot "+snapshot, func() *hostproto.CompleteSnapshotRequest { return view.snapshots[snapshot] })
}

func waitLog(t *testing.T, s *hostServer, container, text string) {
	t.Helper()
	testkit.Eventually(t, fmt.Sprintf("%q appears in the container log", text), func() bool {
		return strings.Contains(s.containerLog(container), text)
	})
}

func TestAHostThatReportsNoCheckpointingFailsASnapshotAndKeepsThePodServing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	if session.hello.GetAbilities().GetCheckpoint() {
		t.Skip("this host checkpoints")
	}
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
			ContainerId: id, SnapshotId: snapshotID, UploadUrl: store.URL + "/snapshot", Deadline: timestamppb.New(time.Now().Add(testkit.WaitLimit)), Ready: probe,
		}}})
		r := e.snapshotOutcome(snapshotID)
		if _, err := os.Stat(filepath.Join(e.stateDir, "snapshots", snapshotID)); !os.IsNotExist(err) {
			t.Fatalf("the snapshot directory remains: %v", err)
		}
		return r
	}
	began := time.Now()
	r := snapshot(&hostproto.ReadinessProbe{Path: "/", Port: 8000, TimeoutSeconds: int32(testkit.WaitLimit.Seconds()), IntervalSeconds: 0.2})
	if r.GetFailure() == "" {
		t.Fatalf("snapshot outcome %v on a host that reported no checkpointing", r)
	}
	t.Logf("probe and checkpoint attempt took %s", time.Since(began))
	if listing := e.server.data.forward(t, portHead(id, 8000, "/"), ""); listing.status != http.StatusOK {
		t.Fatalf("a request as the failed checkpoint ended was answered %d, refused %v; want it served once the supervisor reattached", listing.status, listing.err)
	}
	r = snapshot(&hostproto.ReadinessProbe{Path: "/", Port: 8001, TimeoutSeconds: 1, IntervalSeconds: 0.2})
	if !strings.Contains(r.GetFailure(), "not ready") {
		t.Fatalf("snapshot of an unready container %v", r)
	}
	select {
	case <-uploads:
		t.Fatal("a failed snapshot uploaded something")
	default:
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
	target := startTargetServer(t, e.label())
	command := countingPod(target)
	command[2] = "held = open('/workspace/written', 'w+')\nheld.write('before the snapshot')\nheld.flush()\n" + command[2]
	start := e.podCommand(&hostproto.PodWorkload{Command: command, Ports: []int32{8000}})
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
		ContainerId: id, SnapshotId: snapshotID, UploadUrl: store.URL, Deadline: timestamppb.New(time.Now().Add(testkit.WaitLimit)),
		Ready: &hostproto.ReadinessProbe{Path: "/", Port: 8000, TimeoutSeconds: int32(testkit.WaitLimit.Seconds()), IntervalSeconds: 0.2},
	}}})
	r := e.snapshotOutcome(snapshotID)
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
		restored := e.podCommand(&hostproto.PodWorkload{Command: command, Ports: []int32{8000}, Network: &hostproto.NetworkPolicy{Block: true}})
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
		if written := e.server.data.forward(t, controlHead(restoredID, http.MethodGet, "/files/content?path=/workspace/written"), ""); written.body != "before the snapshot" {
			t.Fatalf("the restored pod's workspace holds %+v; want the file it wrote before the snapshot", written)
		}
	}
}

func withoutLayout(t *testing.T, archive []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	reader, writer := tar.NewReader(bytes.NewReader(archive)), tar.NewWriter(&out)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == snapshotLayoutFile {
			continue
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(writer, reader); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestASnapshotRestoresIntoTheMountsItsContainerHadWhateverTheStartWouldMount(t *testing.T) {
	t.Parallel()
	if imagefstest.OCIRuntime() != "runsc" {
		t.Skip("needs LAZYCLOUD_TEST_OCI_RUNTIME=runsc")
	}
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	target := startTargetServer(t, e.label())
	pod := func() *hostproto.ServerMessage {
		start := e.podCommand(&hostproto.PodWorkload{Command: countingPod(target), Ports: []int32{8000}})
		start.GetStart().Checkpointable = true
		return start
	}
	start := pod()
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, id, "count 5 open")
	var mu sync.Mutex
	archives := map[string][]byte{}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			archives[r.URL.Path], _ = io.ReadAll(r.Body)
			return
		}
		_, _ = w.Write(archives[r.URL.Path])
	}))
	t.Cleanup(store.Close)
	const recorded, before = "/recorded", "/before"
	snapshotID := uuid.NewString()
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Snapshot{Snapshot: &hostproto.SnapshotContainer{
		ContainerId: id, SnapshotId: snapshotID, UploadUrl: store.URL + recorded, Deadline: timestamppb.New(time.Now().Add(testkit.WaitLimit)),
		Ready: &hostproto.ReadinessProbe{Path: "/", Port: 8000, TimeoutSeconds: int32(testkit.WaitLimit.Seconds()), IntervalSeconds: 0.2},
	}}})
	if r := e.snapshotOutcome(snapshotID); r.GetFailure() != "" {
		t.Fatalf("snapshot outcome %v", r)
	}
	atSnapshot := lastCount(e.server.containerLog(id))
	mu.Lock()
	archives[before] = withoutLayout(t, archives[recorded])
	if len(archives[before]) == len(archives[recorded]) {
		t.Fatal("the snapshot records no layout")
	}
	mu.Unlock()

	for _, path := range []string{recorded, before} {
		mu.Lock()
		sum := sha256.Sum256(archives[path])
		mu.Unlock()
		restored := pod()
		restored.GetStart().Source = nil
		restored.GetStart().Restore = &hostproto.SnapshotRestore{SnapshotId: snapshotID, Url: store.URL + path, Sha256: hex.EncodeToString(sum[:])}
		restoredID := restored.GetStart().GetContainerId()
		session.send(t, restored)
		if ready := session.phase(t, restoredID, hostproto.ContainerPhase_CONTAINER_PHASE_READY); ready.GetRestoreFailed() != "" {
			t.Fatalf("restoring %s: %v", path, ready)
		}
		testkit.Eventually(t, "the pod restored from "+path+" counts on from its snapshot", func() bool {
			return lastCount(e.server.containerLog(restoredID)) > atSnapshot
		})
		if strings.Contains(e.server.containerLog(restoredID), "count 1 ") {
			t.Fatalf("the pod restored from %s started counting over", path)
		}
		session.send(t, stopCommand(restoredID, 0))
		session.phase(t, restoredID, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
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
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED {
		t.Fatalf("failed restore exit %v", exit)
	}

	corrupt := e.startCommand("app:handle", 1)
	corrupt.GetStart().Checkpointable = true
	corrupt.GetStart().Restore = restore(false)
	corrupt.GetStart().Restore.Sha256 = strings.Repeat("0", 64)
	session.send(t, corrupt)
	exit = session.phase(t, corrupt.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
	if exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED || strings.Contains(exit.GetMessage(), "digest") {
		t.Fatalf("corrupt snapshot exit %v", exit)
	}
}

func TestPublishFilesystemPushesAnImage(t *testing.T) {
	t.Parallel()
	registry := startTestRegistry(t)
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{
		"sh", "-c", "echo published > /tmp/proof && echo kept > /workspace/marker && echo written && exec sleep 600",
	}})
	start.GetStart().Image = readableImage(t, e.label())
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, id, "written")
	requestID := uuid.NewString()
	repository := registry + "/lazycloud/filesystems"
	began := time.Now()
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_PublishFilesystem{PublishFilesystem: &hostproto.PublishFilesystem{
		ContainerId: id, RequestId: requestID, Repository: repository, InsecureRegistry: true, Deadline: timestamppb.New(time.Now().Add(5 * time.Minute)),
	}}})
	view := e.server.view
	result := awaited(t, view.awaitBuild, "the outcome of filesystem publish "+requestID, func() *hostproto.CompleteFilesystemImageRequest {
		return view.filesystems[requestID]
	})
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
	out, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--label", e.label(), result.GetReference(), "cat", "/tmp/proof").Output()
	if err != nil || strings.TrimSpace(string(out)) != "published" {
		t.Fatalf("run the published image: %v: %s", err, out)
	}
	config, err := exec.CommandContext(t.Context(), "docker", "image", "inspect", "-f", "{{json .Config.Cmd}} {{.Config.WorkingDir}}", result.GetReference()).Output()
	if err != nil || !strings.Contains(string(config), `["sh"] /srv`) {
		t.Fatalf("published image config %s: %v", config, err)
	}
	from := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", "echo workspace holds $(cat /workspace/marker); exec sleep 600"}})
	from.GetStart().Image, from.GetStart().Source = result.GetReference(), nil
	next := from.GetStart().GetContainerId()
	// Docker keeps an image a container still uses, so the container goes
	// before the cleanup above removes the image.
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "rm", "-f", "lazycloud-"+next).Run() })
	session.send(t, from)
	session.phase(t, next, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, next, "workspace holds")
	if log := e.server.containerLog(next); !strings.Contains(log, "workspace holds kept") {
		t.Fatalf("a container started from the filesystem image logged %q", log)
	}
}

func readableImage(t *testing.T, label string) string {
	t.Helper()
	return builtImage(t, "lazycloud-agent-test-fs:"+uuid.NewString()[:8],
		"FROM "+copyOf(t, platformimages.Mount)+"\nRUN chmod a+r /etc/shadow && chmod a+rx /root && mkdir -p /srv\nWORKDIR /srv\n", "--label", label)
}

// builtImage builds dockerfile as tag and removes the image when t ends.
func builtImage(t *testing.T, tag, dockerfile string, flags ...string) string {
	t.Helper()
	args := append(append([]string{"build", "-q"}, flags...), "-t", tag, "-")
	if out, err := testkit.DockerWithInput(t, dockerfile, args...); err != nil {
		t.Fatalf("build test image %s: %v: %s", tag, err, out)
	}
	t.Cleanup(func() { _, _ = testkit.Docker(t, "rmi", "-f", tag) })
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
