//go:build hostruntime

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"github.com/vishvananda/netlink"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/supervisor/supervisortest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const podCaller = `
import os, socket
own = socket.create_server(("0.0.0.0", 8000))
os.setgid(65534)
os.setuid(65534)
conn = socket.create_connection(("web.shop.internal", 8000), timeout=30)
conn.sendall(b"GET / HTTP/1.0\r\n\r\n")
conn.shutdown(socket.SHUT_WR)
reply = b""
while chunk := conn.recv(65536):
    reply += chunk
print("the pod answered", reply.split(b"\r\n")[0].decode(), flush=True)
`

func TestAContainerReachesAPodByNameOnAPortItAlsoListensOn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	pod := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000}})
	session.send(t, pod)
	session.phase(t, pod.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	s := newPodServer(nil, &hostproto.PodRoute{ContainerId: pod.GetStart().GetContainerId()})
	e.server.data.pods.Store(s)

	caller := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", podCaller}})
	id := caller.GetStart().GetContainerId()
	session.send(t, &hostproto.ServerMessage{Body: &hostproto.ServerMessage_InternalNetworks{InternalNetworks: &hostproto.InternalNetworks{
		Networks: []*hostproto.InternalNetwork{{ContainerIds: []string{id}, Pods: []*hostproto.InternalPod{{Name: "web.shop.internal", Address: "198.18.0.5"}}}},
	}}})
	session.send(t, caller)
	waitLog(t, e.server, id, "the pod answered HTTP/1.0 200 OK")
	if asked := <-s.asked; asked.GetContainerId() != id || asked.GetAddress() != "198.18.0.5" || asked.GetPort() != 8000 {
		t.Fatalf("the agent asked the server for %v; want the calling container, the pod's address and port 8000", asked)
	}
	session.await(t, "the agent reports the pod's container in use by a pod connection", func() bool {
		return slices.ContainsFunc(session.received, func(m *hostproto.HostMessage) bool {
			return slices.Contains(m.GetPodConnections().GetContainerIds(), pod.GetStart().GetContainerId())
		})
	})
}

func (e *env) bridgeAddress(t *testing.T, container string) netip.Addr {
	t.Helper()
	return netip.MustParseAddr(supervisortest.NetworkField(t, "lazycloud-"+container, "IPAddress"))
}

func (e *env) bridgeGateway(t *testing.T) netip.Addr {
	t.Helper()
	inspect, err := e.docker.NetworkInspect(t.Context(), dockerBridge, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, config := range inspect.Network.IPAM.Config {
		if config.Gateway.Is4() {
			return config.Gateway
		}
	}
	t.Fatal("the bridge has no IPv4 gateway")
	return netip.Addr{}
}

func podNames(named map[string]string, containers ...string) *hostproto.ServerMessage {
	network := &hostproto.InternalNetwork{ContainerIds: containers}
	for _, name := range slices.Sorted(maps.Keys(named)) {
		network.Pods = append(network.Pods, &hostproto.InternalPod{Name: name, Address: named[name]})
	}
	return &hostproto.ServerMessage{Body: &hostproto.ServerMessage_InternalNetworks{InternalNetworks: &hostproto.InternalNetworks{
		Networks: []*hostproto.InternalNetwork{network},
	}}}
}

const podClient = `
import socket, sys, time
def echo(conn, message):
    try:
        conn.sendall(message)
        return conn.recv(len(message)) == message
    except OSError:
        return False
conn = socket.create_connection(("db.shop.internal", int(sys.argv[1])), timeout=120)
if not echo(conn, b"ping"):
    print("the connection closed", flush=True)
    sys.exit()
print("echoed once", flush=True)
while "go.shop.internal" not in open("/etc/hosts").read():
    time.sleep(0.05)
if echo(conn, b"more"):
    print("echoed twice", flush=True)
conn.shutdown(socket.SHUT_WR)
print("the pod ended with", conn.recv(1), flush=True)
`

func TestAContainersConnectionReachesAPodOnAnotherHost(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		route  func(*testing.T, *podHost) *hostproto.PodRoute
		relays int32
		busy   bool
	}{
		"directly to the pod's host": {route: func(_ *testing.T, h *podHost) *hostproto.PodRoute { return h.route() }},
		"through the server when the pod's host accepts no connections": {relays: 1, route: func(_ *testing.T, h *podHost) *hostproto.PodRoute {
			return &hostproto.PodRoute{ContainerId: h.container.id}
		}},
		"through the server when the direct dial fails": {relays: 1, route: func(t *testing.T, h *podHost) *hostproto.PodRoute {
			closed, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			_ = closed.Close()
			route := h.route()
			route.Address = closed.Addr().String()
			return route
		}},
		"through the server when the pod's host presents another certificate": {relays: 1, route: func(t *testing.T, h *podHost) *hostproto.PodRoute {
			route := h.route()
			another, err := newPodCertificate()
			if err != nil {
				t.Fatal(err)
			}
			route.Certificate = another.Certificate[0]
			return route
		}},
		"through the server when the pod's host lacks the container": {relays: 1, route: func(_ *testing.T, h *podHost) *hostproto.PodRoute {
			route := h.route()
			route.Ticket = hostproto.SignPodTicket(h.signer, uuid.New(), h.workspace, h.port, time.Now().Add(time.Minute))
			return route
		}},
		"not at all when the pod's host has no room for the workspace": {busy: true, route: func(t *testing.T, h *podHost) *hostproto.PodRoute {
			for range maxWorkspacePodConnections {
				if answer, _ := h.present(t, h.ticket(h.signer, h.workspace, time.Now().Add(time.Minute))); answer != podAdmitted {
					t.Fatalf("the pod's host answered %d before the workspace held its share", answer)
				}
			}
			return h.route()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pod := newPodHost(t)
			s := newPodServer(pod, tc.route(t, pod))
			e := newEnv(t)
			e.server.data.pods.Store(s)
			e.startAgent()
			session := e.session()
			caller := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", podClient, strconv.Itoa(int(pod.port))}})
			id := caller.GetStart().GetContainerId()
			named := map[string]string{"db.shop.internal": "198.18.0.7"}
			session.send(t, podNames(named, id))
			session.send(t, caller)
			if tc.busy {
				waitLog(t, e.server, id, "the connection closed")
				if relays := s.relays.Load(); relays != 0 {
					t.Fatalf("the server relayed %d connections past the workspace's share of the pod's host", relays)
				}
				return
			}
			waitLog(t, e.server, id, "echoed once")
			if asked := <-s.asked; asked.GetContainerId() != id || asked.GetAddress() != "198.18.0.7" || asked.GetPort() != int32(pod.port) {
				t.Fatalf("the agent asked for %v; want its container, the pod's address and port", asked)
			}
			if tc.relays == 0 {
				select {
				case <-s.finished:
				case <-time.After(testkit.WaitLimit):
					t.Fatal("the agent kept its call to the server open after it reached the pod's host")
				}
			}
			named["go.shop.internal"] = "198.18.0.8"
			session.send(t, podNames(named, id))
			waitLog(t, e.server, id, "echoed twice")
			waitLog(t, e.server, id, "the pod ended with b''")
			if relays := s.relays.Load(); relays != tc.relays {
				t.Fatalf("the server relayed %d connections; want %d", relays, tc.relays)
			}
		})
	}
}

const strayConnect = `
import socket, sys
def reached(host, port):
    try:
        conn = socket.create_connection((host, port), timeout=3)
    except ConnectionRefusedError:
        return "refused"
    except OSError:
        return "dropped"
    try:
        conn.sendall(b"ping")
        return "open" if conn.recv(4) else "closed"
    except OSError:
        return "closed"
datagram = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
for target in sys.argv[2:]:
    host, port = target.rsplit(":", 1)
    try:
        datagram.sendto(b"ping", (host, int(port)))
    except OSError:
        pass
print(sys.argv[1], " ".join(reached(*target.rsplit(":", 1)) for target in sys.argv[2:]), flush=True)
`

func podRangeListener(t *testing.T, gateway netip.Addr) (control, pod string, received func() int32) {
	t.Helper()
	const address = "198.19.255.254"
	if out, err := exec.CommandContext(t.Context(), "ip", "addr", "replace", address+"/32", "dev", "lo").CombinedOutput(); err != nil {
		t.Fatalf("hold a pod address on the host: %v: %s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "ip", "addr", "del", address+"/32", "dev", "lo").Run()
	})
	pod, count := echoListener(t, "tcp4", address+":0")
	datagrams, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", pod)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = datagrams.Close() })
	go func() {
		for {
			if _, _, err := datagrams.ReadFrom(make([]byte, 16)); err != nil {
				return
			}
			count.Add(1)
		}
	}()
	local, err := (&net.Dialer{}).DialContext(t.Context(), "tcp4", pod)
	if err != nil {
		t.Fatalf("the host does not reach its own listener: %v", err)
	}
	echoed(t, local, "ping")
	_ = local.Close()
	count.Store(0)
	control, _ = echoListener(t, "tcp4", netip.AddrPortFrom(gateway, 0).String())
	return control, pod, count.Load
}

// Not parallel: every agent's table covers the bridge they share here, and one
// that leaves containers running drops what it would have refused.
func TestOnlyAPodOfAContainersWorkspaceIsReachedAtAPodAddress(t *testing.T) {
	e := newEnv(t)
	s := newPodServer(nil, nil)
	e.server.data.pods.Store(s)
	e.startAgent()
	session := e.session()
	control, pod, received := podRangeListener(t, e.bridgeGateway(t))

	t.Run("a container that is not the agent's keeps the machine's own ports and is refused at a pod address", func(t *testing.T) {
		for range 64 {
			name := "lazycloud-stray-" + uuid.NewString()[:8]
			testkit.MustDocker(t, "run", "-d", "--name", name, "--label", e.label(), copyOf(t, testImage), "sleep", "600")
			t.Cleanup(func() { _, _ = testkit.Docker(t, "rm", "-f", name) })
			if tableHolds(t, "containers", netip.MustParseAddr(supervisortest.NetworkField(t, name, "IPAddress"))) {
				continue
			}
			out, err := testkit.Docker(t, "exec", name, "python3", "-c", strayConnect, "stray", control, pod)
			if err != nil || !strings.Contains(out, "stray open refused") {
				t.Fatalf("the container printed %q, %v; want the host's address open and the pod address refused", out, err)
			}
			return
		}
		t.Fatal("Docker gave a container no address that no agent's table keeps")
	})
	t.Run("an agent's container is refused at a port of its host and at an address that is no pod of its workspace", func(t *testing.T) {
		start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", strayConnect, "mine", control, pod}})
		id := start.GetStart().GetContainerId()
		session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
		session.send(t, start)
		waitLog(t, e.server, id, "mine ")
		if log := e.server.containerLog(id); !strings.Contains(log, "mine refused refused") {
			t.Fatalf("the container printed %q; want a listener at the bridge gateway and the pod address both refused", log)
		}
	})
	if n := received(); n != 0 {
		t.Fatalf("%d connections and datagrams from containers reached a pod address on the host", n)
	}
	select {
	case asked := <-s.asked:
		t.Fatalf("the agent asked the server for %v", asked)
	default:
	}
}

const fleetPorts = `
import socket, sys
def reached(port):
    try:
        socket.create_connection((sys.argv[1], int(port)), timeout=3).close()
    except ConnectionRefusedError:
        return "refused"
    except OSError:
        return "dropped"
    return "open"
print("ports", " ".join(reached(port) for port in sys.argv[2:]), flush=True)
`

func TestAFleetHostsContainersReachNoPortTheFleetOpensBetweenHosts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent(func(cfg *Config) {
		cfg.JoinToken, cfg.CloudHostID, cfg.IMDSEndpoint, cfg.InterruptionPoll = "", e.server.hostID, newIMDSEmulator(t).URL, time.Second
	})
	session := e.session()
	gateway := e.bridgeGateway(t)
	ports := []string{"0", strconv.Itoa(hostproto.VolumePeerPort), strconv.Itoa(hostproto.PodPort)}
	for i, port := range ports {
		address := net.JoinHostPort(gateway.String(), port)
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", address)
		if errors.Is(err, syscall.EADDRINUSE) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp4", address)
			if err != nil {
				t.Fatalf("nothing answers the host at %s: %v", address, err)
			}
			_ = conn.Close()
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		_, ports[i], _ = net.SplitHostPort(listener.Addr().String())
	}
	start := e.podCommand(&hostproto.PodWorkload{Command: append([]string{"python3", "-c", fleetPorts, gateway.String()}, ports...)})
	session.send(t, start)
	id := start.GetStart().GetContainerId()
	waitLog(t, e.server, id, "ports ")
	if log := e.server.containerLog(id); !strings.Contains(log, "ports refused dropped dropped") {
		t.Fatalf("the container printed %q; want a port the host listens on refused and the fleet's ports dropped", log)
	}
}

func TestAContainerReachesNoInstanceMetadataService(t *testing.T) {
	t.Parallel()
	metadata := awayTargets(t, imagefstest.Label+"=metadata-"+uuid.NewString()[:8], instanceMetadata)[0]
	for _, tc := range []struct {
		name  string
		fleet bool
	}{
		{name: "joined machine"},
		{name: "fleet host", fleet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.startAgent(func(cfg *Config) {
				if tc.fleet {
					cfg.JoinToken, cfg.CloudHostID, cfg.IMDSEndpoint, cfg.InterruptionPoll = "", e.server.hostID, newIMDSEmulator(t).URL, time.Second
				}
			})
			session := e.session()
			start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", strayConnect, "metadata", metadata}})
			id := start.GetStart().GetContainerId()
			session.send(t, start)
			waitLog(t, e.server, id, "metadata ")
			if log := e.server.containerLog(id); !strings.Contains(log, "metadata refused") {
				t.Fatalf("the container printed %q; want the metadata service refused", log)
			}
		})
	}
}

const hostsWatcher = `
import os, time
with open("/etc/hosts", "a") as hosts:
    hosts.write("10.0.0.9 mine\n")
shown, truncated = None, False
while True:
    data = b""
    with open("/etc/hosts", "rb", buffering=0) as hosts:
        while piece := hosts.read(16):
            data += piece
    names = {}
    for line in data.decode(errors="replace").splitlines():
        fields = line.split("#")[0].split()
        for name in fields[1:]:
            if name == "mine" or name.endswith(".internal"):
                names[name] = fields[0]
    now = " ".join(f"{name}={names[name]}" for name in sorted(names))
    if now != shown:
        print("names", now, "end", flush=True)
        shown = now
    if "truncate.shop.internal" in names and not truncated:
        os.truncate("/etc/hosts", 0)
        truncated = True
    time.sleep(0.01)
`

func TestAContainersHostsFileNamesThePodsItReachesAndKeepsItsOwnLines(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", hostsWatcher}})
	id := start.GetStart().GetContainerId()
	states := []map[string]string{
		{"db.shop.internal": "198.18.0.1"},
		{"db.shop.internal": "198.18.0.1", "cache.shop.internal": "198.18.0.2"},
		{"db.shop.internal": "198.18.0.3", "cache.shop.internal": "198.18.0.2"},
		{"cache.shop.internal": "198.18.0.2"},
		{},
		{"db.shop.internal": "198.18.0.1"},
	}
	shown := func(state map[string]string, own bool) string {
		names := maps.Clone(state)
		if own {
			names["mine"] = "10.0.0.9"
		}
		line := "names"
		for _, name := range slices.Sorted(maps.Keys(names)) {
			line += " " + name + "=" + names[name]
		}
		return line + " end"
	}
	session.send(t, podNames(states[0], id))
	session.send(t, start)
	for i, state := range append(states, states...) {
		session.send(t, podNames(state, id))
		waitLog(t, e.server, id, shown(state, true))
		if without := shown(states[3], true); i == 1 && strings.Contains(e.server.containerLog(id), without) {
			t.Fatal("a name the container kept went out of its hosts file while another was added")
		}
	}
	ever := map[string]bool{"mine=10.0.0.9": true}
	for _, state := range states {
		for name, address := range state {
			ever[name+"="+address] = true
		}
	}
	for line := range strings.Lines(e.server.containerLog(id)) {
		for _, name := range strings.Fields(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "names"), "end")) {
			if !ever[name] {
				t.Fatalf("the container resolved %s, which no pod ever was: %q", name, line)
			}
		}
	}
	emptied := map[string]string{"db.shop.internal": "198.18.0.1", "truncate.shop.internal": "198.18.0.9"}
	session.send(t, podNames(emptied, id))
	waitLog(t, e.server, id, shown(emptied, false))
}

const hostsGrower = `
import os, time
os.truncate("/etc/hosts", 1 << 36)
print("grown", flush=True)
time.sleep(3600)
`

func TestAHostsFilePastTheBoundGetsNoNamesAndHoldsUpNoOtherContainer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	grower := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", hostsGrower}})
	watcher := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", hostsWatcher}})
	ids := []string{grower.GetStart().GetContainerId(), watcher.GetStart().GetContainerId()}
	session.send(t, grower)
	waitLog(t, e.server, ids[0], "grown")
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.1"}, ids...))
	testkit.Eventually(t, "the agent says it does not manage the grown hosts file", func() bool {
		return e.logged("hosts file does not name its pods", ids[0]) != ""
	})
	session.send(t, watcher)
	waitLog(t, e.server, ids[1], "names db.shop.internal=198.18.0.1 mine=10.0.0.9 end")
	if a := e.running; a.run.err != nil {
		t.Fatalf("the agent stopped: %v", a.run.err)
	}
}

const podProbe = `
import socket, sys, time
for target in sys.argv[1:]:
    try:
        socket.create_connection((target, 8000), timeout=3).recv(1)
    except OSError:
        pass
print("probed", flush=True)
time.sleep(3600)
`

// Not parallel: Docker gives a new container the lowest free address, which
// is the stopped container's only while no other test starts one.
func TestAnAddressReusedByANewContainerBelongsToTheNewOne(t *testing.T) { //nolint:paralleltest // see above
	e := newEnv(t)
	s := newPodServer(nil, nil)
	e.server.data.pods.Store(s)
	e.startAgent()
	session := e.session()
	first := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", podProbe}})
	firstID := first.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.1"}, firstID))
	session.send(t, first)
	waitLog(t, e.server, firstID, "probed")
	address := e.bridgeAddress(t, firstID)
	session.send(t, stopCommand(firstID, 0))
	session.phase(t, firstID, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)

	second := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", podProbe, "198.18.0.1", "198.18.0.2"}})
	secondID := second.GetStart().GetContainerId()
	session.send(t, &hostproto.ServerMessage{Body: &hostproto.ServerMessage_InternalNetworks{InternalNetworks: &hostproto.InternalNetworks{
		Networks: []*hostproto.InternalNetwork{
			{ContainerIds: []string{firstID}, Pods: []*hostproto.InternalPod{{Name: "db.shop.internal", Address: "198.18.0.1"}}},
			{ContainerIds: []string{secondID}, Pods: []*hostproto.InternalPod{{Name: "web.shop.internal", Address: "198.18.0.2"}}},
		},
	}}})
	session.send(t, second)
	waitLog(t, e.server, secondID, "probed")
	if got := e.bridgeAddress(t, secondID); got != address {
		t.Fatalf("Docker gave the new container %s, not the stopped one's %s; this test needs it reused", got, address)
	}
	if asked := <-s.asked; len(s.asked) != 0 || asked.GetContainerId() != secondID || asked.GetAddress() != "198.18.0.2" {
		t.Fatalf("the agent asked the server for %v and %d more; want only the new container's own pod", asked, len(s.asked))
	}
}

func TestAnAgentReplacesTheTableOfOneThatIsGoneAndRedirectsNothingOnceItStops(t *testing.T) {
	t.Parallel()
	stale := staleTable(t)
	e := newEnv(t)
	agent := e.startAgent()
	session := e.session()
	testkit.Eventually(t, "the table whose agent is gone goes once the next agent has adopted its containers", func() bool {
		return !slices.Contains(bridgeTables(t, nftables.TableFamilyIPv4, hostproto.BridgeTablePrefix), stale)
	})
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000}})
	id := start.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	address := e.bridgeAddress(t, id)
	testkit.Eventually(t, "the running agent's table redirects its container's pod address", func() bool {
		return tableHolds(t, "pods", address)
	})
	agent.stop()
	if tableHolds(t, "pods", address) {
		t.Fatal("a stopped agent's table still redirects its container's pod address")
	}
	if !tableHolds(t, "containers", address) {
		t.Fatal("a stopped agent's table no longer keeps its container, which runs on, from the host")
	}
}

func TestPodNamesReachAContainerRestoredFromACheckpoint(t *testing.T) {
	t.Parallel()
	if imagefstest.OCIRuntime() != "runsc" {
		t.Skip("needs LAZYCLOUD_TEST_OCI_RUNTIME=runsc")
	}
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	watching := []string{"sh", "-c", `python3 -m http.server 8000 >/dev/null 2>&1 & exec python3 -c "$0"`, hostsWatcher}
	start := e.podCommand(&hostproto.PodWorkload{Command: watching, Ports: []int32{8000}})
	start.GetStart().Checkpointable = true
	id := start.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.1"}, id))
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, id, "names db.shop.internal=198.18.0.1 mine=10.0.0.9 end")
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
	session.send(t, &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Snapshot{Snapshot: &hostproto.SnapshotContainer{
		ContainerId: id, SnapshotId: snapshotID, UploadUrl: store.URL, Deadline: timestamppb.New(time.Now().Add(testkit.WaitLimit)),
		Ready: &hostproto.ReadinessProbe{Path: "/", Port: 8000, TimeoutSeconds: int32(testkit.WaitLimit.Seconds()), IntervalSeconds: 0.2},
	}}})
	r := e.snapshotOutcome(snapshotID)
	if r.GetFailure() != "" {
		t.Fatalf("snapshot outcome %v", r)
	}
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.2"}, id))
	waitLog(t, e.server, id, "names db.shop.internal=198.18.0.2 mine=10.0.0.9 end")

	restored := e.podCommand(&hostproto.PodWorkload{Command: watching, Ports: []int32{8000}})
	restored.GetStart().Checkpointable = true
	restored.GetStart().Restore = &hostproto.SnapshotRestore{SnapshotId: snapshotID, Url: store.URL, Sha256: r.GetSha256()}
	restoredID := restored.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.3"}, restoredID))
	session.send(t, restored)
	if ready := session.phase(t, restoredID, hostproto.ContainerPhase_CONTAINER_PHASE_READY); ready.GetRestoreFailed() != "" {
		t.Fatalf("restore report %v", ready)
	}
	waitLog(t, e.server, restoredID, "db.shop.internal=198.18.0.3")
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.3", "cache.shop.internal": "198.18.0.4"}, restoredID))
	waitLog(t, e.server, restoredID, "names cache.shop.internal=198.18.0.4 db.shop.internal=198.18.0.3")
}

const podVictim = `
import socket, threading, time, urllib.request
def datagrams():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("0.0.0.0", 9999))
    while True:
        print("got", s.recvfrom(100)[0].decode(), flush=True)
threading.Thread(target=datagrams, daemon=True).start()
while "go.b.internal" not in open("/etc/hosts").read():
    time.sleep(0.05)
print("victim reached its pod:", urllib.request.urlopen("http://db.b.internal:8000/", timeout=60).status, flush=True)
time.sleep(3600)
`

const dockerPodReach = `set -u
get() { wget -q -T 5 -O /dev/null "$1"; }
until get http://web.a.internal:8000/; do sleep 0.3; done
echo pod own reached
cd / && tar -c bin/busybox lib/ld-musl-* | docker import - box >/dev/null
nested() { docker run --rm $1 box /bin/busybox wget -q -T 5 -O /dev/null "$2"; }
nested "" http://%[1]s:8000/ && echo nested bridged own reached
nested "--network host" http://%[1]s:8000/ && echo nested host own reached
nested "--network host" http://web.a.internal:8000/ && echo nested host own reached by name
nested "" http://%[2]s:8000/ || echo nested bridged other refused
nested "--network host" http://%[2]s:8000/ || echo nested host other refused
get http://%[2]s:8000/ || echo pod other refused
echo reach done
exec sleep 600
`

const takeIdentity = `set -u
variant=$1 own=$2 gateway=$3 victim=$4 victim_mac=$5 pod=$6
real_mac=$(cat /sys/class/net/eth0/address)
had=$(ip -4 -o addr show dev eth0 | awk '{print $4}')
restore() {
  ip addr flush dev eth0
  ip link set dev eth0 address "$real_mac"
  if [ -n "$had" ]; then ip addr add "$had" dev eth0; ip route replace default via "$gateway" dev eth0; fi
}
trap restore EXIT
source=$own
case $variant in ip | both) source=$victim ;; esac
case $variant in mac | both) ip link set dev eth0 address "$victim_mac" ;; esac
ip addr flush dev eth0
ip addr add "$source/16" dev eth0
ip route replace default via "$gateway" dev eth0
echo "took $(ip -4 -o addr show dev eth0 | awk '{print $4}') $(cat /sys/class/net/eth0/address)"
arping -c 2 -U -I eth0 -s "$source" "$gateway" >/dev/null 2>&1
arping -c 2 -A -I eth0 -s "$source" "$gateway" >/dev/null 2>&1
if wget -q -T 3 -O /dev/null "http://$pod:8000/"; then echo "$variant connected"; else echo "$variant refused"; fi
`

const deliveredElsewhere = `
import socket, sys
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0800))
s.bind(("eth0", 0))
victim = socket.inet_aton(sys.argv[1])
print("watching", flush=True)
while True:
    frame, meta = s.recvfrom(65535)
    if meta[2] != socket.PACKET_OUTGOING and frame[30:34] == victim:
        print("captured", frame[:6].hex(":"), "from", frame[6:12].hex(":"), socket.inet_ntoa(frame[26:30]), flush=True)
`

func TestAContainerWithADockerDaemonReachesOnlyItsOwnWorkspacesPods(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent(allowDocker)
	session := e.session()
	target := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000}})
	session.send(t, target)
	session.phase(t, target.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	s := newPodServer(nil, &hostproto.PodRoute{ContainerId: target.GetStart().GetContainerId()})
	e.server.data.pods.Store(s)
	asked := func() map[string][]string {
		byContainer := map[string][]string{}
		for len(s.asked) > 0 {
			ask := <-s.asked
			byContainer[ask.GetContainerId()] = append(byContainer[ask.GetContainerId()], ask.GetAddress())
		}
		return byContainer
	}

	const ownPod, victimPod = "198.18.0.10", "198.18.0.20"
	victim := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", podVictim}})
	docker := e.podCommand(&hostproto.PodWorkload{Command: []string{"sh", "-c", fmt.Sprintf(dockerPodReach, ownPod, victimPod)}})
	withImage(t, docker, testDockerImage)
	docker.GetStart().Docker, docker.GetStart().Source = true, nil
	id, victimID := docker.GetStart().GetContainerId(), victim.GetStart().GetContainerId()
	names := func(victimNames map[string]string) {
		session.send(t, &hostproto.ServerMessage{Body: &hostproto.ServerMessage_InternalNetworks{InternalNetworks: &hostproto.InternalNetworks{
			Networks: []*hostproto.InternalNetwork{
				podNames(map[string]string{"web.a.internal": ownPod}, id).GetInternalNetworks().GetNetworks()[0],
				podNames(victimNames, victimID).GetInternalNetworks().GetNetworks()[0],
			},
		}}})
	}
	names(map[string]string{"db.b.internal": victimPod})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the victim printed:\n%s\nthe Docker pod printed:\n%s", e.server.containerLog(victimID), e.server.containerLog(id))
		}
	})
	session.send(t, victim)
	session.send(t, docker)
	waitLog(t, e.server, id, "reach done")
	log := e.server.containerLog(id)
	for _, line := range []string{
		"pod own reached", "nested bridged own reached", "nested host own reached",
		"nested bridged other refused", "nested host other refused", "pod other refused",
	} {
		if !strings.Contains(log, line) {
			t.Errorf("the Docker pod did not print %q:\n%s", line, log)
		}
	}
	t.Logf("a nested host-network container resolves the pod's name: %t", strings.Contains(log, "nested host own reached by name"))
	if got := asked(); len(got) != 1 || len(got[id]) < 3 || slices.ContainsFunc(got[id], func(address string) bool { return address != ownPod }) {
		t.Fatalf("the agent asked the server for %v; want only the Docker pod's own pod, for it and its nested containers", got)
	}

	pod, victimName := "lazycloud-"+id, "lazycloud-"+victimID
	beside := func(image string, args ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), "docker", append([]string{
			"run", "--rm", "--label", e.label(), "--network", "container:" + pod, "--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", "--entrypoint", args[0], image,
		}, args[1:]...)...)
	}
	watcher := beside(copyOf(t, testImage), "python3", "-uc", deliveredElsewhere, supervisortest.NetworkField(t, victimName, "IPAddress"))
	watched := lockedLog{wakeWaits: func() {}}
	watcher.Stdout = &watched
	if err := watcher.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = watcher.Process.Kill(); _ = watcher.Wait() })
	saw := func(text string) bool {
		watched.mu.Lock()
		defer watched.mu.Unlock()
		return strings.Contains(watched.buf.String(), text)
	}
	testkit.Eventually(t, "the watcher beside the Docker pod is up", func() bool { return saw("watching") })
	datagrams, err := (&net.Dialer{}).DialContext(t.Context(), "udp4", net.JoinHostPort(supervisortest.NetworkField(t, victimName, "IPAddress"), "9999"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = datagrams.Close() })
	for _, variant := range []string{"ip", "mac", "both"} {
		out, err := beside(copyOf(t, testDockerImage), "sh", "-c", takeIdentity, "take", variant,
			supervisortest.NetworkField(t, pod, "IPAddress"), e.bridgeGateway(t).String(),
			supervisortest.NetworkField(t, victimName, "IPAddress"), supervisortest.NetworkField(t, victimName, "MacAddress"), victimPod).CombinedOutput()
		took := map[string]string{
			"ip":   "took " + supervisortest.NetworkField(t, victimName, "IPAddress") + "/16 " + supervisortest.NetworkField(t, pod, "MacAddress"),
			"mac":  "took " + supervisortest.NetworkField(t, pod, "IPAddress") + "/16 " + supervisortest.NetworkField(t, victimName, "MacAddress"),
			"both": "took " + supervisortest.NetworkField(t, victimName, "IPAddress") + "/16 " + supervisortest.NetworkField(t, victimName, "MacAddress"),
		}[variant]
		if err != nil || !strings.Contains(string(out), took) {
			t.Fatalf("taking the victim's %s printed %q, %v; want %q", variant, out, err, took)
		}
		if !strings.Contains(string(out), variant+" refused") {
			t.Fatalf("with the victim's %s the Docker pod's interface opened a connection to the victim's pod: %s", variant, out)
		}
		message := "after-" + variant
		testkit.Eventually(t, "the victim still receives what is sent to it", func() bool {
			if saw("captured") {
				watched.mu.Lock()
				defer watched.mu.Unlock()
				t.Fatalf("a packet to the victim arrived at the Docker pod's interface after it took the victim's %s:\n%s\nthe attempt printed:\n%s", variant, watched.buf.String(), out)
			}
			_, _ = datagrams.Write([]byte(message))
			return strings.Contains(e.server.containerLog(victimID), "got "+message)
		})
	}
	if got := asked(); len(got) != 0 {
		t.Fatalf("the agent asked the server for %v while the Docker pod posed as the victim; want nothing", got)
	}
	names(map[string]string{"db.b.internal": victimPod, "go.b.internal": "198.18.0.21"})
	waitLog(t, e.server, victimID, "victim reached its pod: 200")
	if got := asked(); len(got) != 1 || !slices.Equal(got[victimID], []string{victimPod}) {
		t.Fatalf("the agent asked the server for %v; want the victim's own pod, as the victim", got)
	}
}

const bridgePeer = `
import http.server, socket, sys, threading, time, urllib.request
name, gateway, port = sys.argv[1:4]
threading.Thread(target=http.server.ThreadingHTTPServer(("0.0.0.0", 9000), http.server.SimpleHTTPRequestHandler).serve_forever, daemon=True).start()
def reach(host, port):
    try:
        socket.create_connection((host, int(port)), timeout=3).close()
    except OSError:
        return "blocked"
    return "open"
while name not in open("/etc/hosts").read():
    time.sleep(0.05)
print("own pod", urllib.request.urlopen("http://%s:8000/" % name, timeout=60).status, flush=True)
print("gateway", reach(gateway, port), flush=True)
for other in sys.argv[4:]:
    print("other", reach(other, 9000), flush=True)
print("reach done", flush=True)
time.sleep(3600)
`

const bridgeFrames = `
import socket, struct, sys, time
mac = bytes.fromhex(sys.argv[1].replace(":", ""))
own, gateway, other = (socket.inet_aton(a) for a in sys.argv[2:5])
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(3))
s.bind(("eth0", 0))
s.settimeout(0.2)
def answered(target):
    request = b"\xff" * 6 + mac + b"\x08\x06" + struct.pack("!HHBBH", 1, 0x0800, 6, 4, 1) + mac + own + bytes(6) + target
    end = time.monotonic() + 3
    while time.monotonic() < end:
        s.send(request)
        try:
            frame, meta = s.recvfrom(65535)
        except socket.timeout:
            continue
        if meta[2] != socket.PACKET_OUTGOING and frame[12:14] == b"\x08\x06" and frame[20:22] == b"\x00\x02" and frame[28:32] == target:
            return "answered"
    return "silent"
everyone = bytes.fromhex("ff020000000000000000000000000001")
s.send(b"\x33\x33\x00\x00\x00\x01" + mac + b"\x86\xdd" + struct.pack("!IHBB", 6 << 28, 0, 59, 1) + bytes.fromhex("fe80") + bytes(14) + everyone)
s.send(b"\xff" * 6 + mac + b"\x88\xb5" + b"frame of no protocol".ljust(46))
print("gateway", answered(gateway), "other", answered(other), flush=True)
`

const bridgeWatch = `
import socket
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(3))
s.bind(("eth0", 0))
print("watching", flush=True)
while True:
    frame, meta = s.recvfrom(65535)
    if meta[2] != socket.PACKET_OUTGOING:
        source = socket.inet_ntoa(frame[26:30]) if frame[12:14] == b"\x08\x00" else "none"
        print("arrived from", frame[6:12].hex(":"), "kind", frame[12:14].hex(), "source", source, flush=True)
`

func hardwareOf(t *testing.T, address netip.Addr) string {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range interfaces {
		addresses, _ := device.Addrs()
		for _, held := range addresses {
			if prefix, err := netip.ParsePrefix(held.String()); err == nil && prefix.Addr() == address {
				return device.HardwareAddr.String()
			}
		}
	}
	t.Fatalf("no interface of the host holds %s", address)
	return ""
}

func TestContainersOnOneHostExchangeNoFrameAcrossTheBridge(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	agent := e.startAgent()
	session := e.session()
	target := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-m", "http.server", "8000"}, Ports: []int32{8000}})
	session.send(t, target)
	session.phase(t, target.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	e.server.data.pods.Store(newPodServer(nil, &hostproto.PodRoute{ContainerId: target.GetStart().GetContainerId()}))
	gateway := e.bridgeGateway(t).String()
	host, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", net.JoinHostPort(gateway, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	go func() {
		for {
			conn, err := host.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(host.Addr().String())

	peer := func(name, address string, others ...string) (id, container string) {
		start := e.podCommand(&hostproto.PodWorkload{Command: append([]string{"python3", "-c", bridgePeer, name, gateway, port}, others...)})
		id = start.GetStart().GetContainerId()
		session.send(t, podNames(map[string]string{name: address}, id))
		session.send(t, start)
		waitLog(t, e.server, id, "reach done")
		return id, "lazycloud-" + id
	}
	listenerID, listener := peer("db.b.internal", "198.18.0.20")
	callerID, caller := peer("web.a.internal", "198.18.0.10", supervisortest.NetworkField(t, listener, "IPAddress"))
	for id, want := range map[string][]string{listenerID: {"own pod 200", "gateway blocked"}, callerID: {"own pod 200", "gateway blocked", "other blocked"}} {
		for _, line := range want {
			if log := e.server.containerLog(id); !strings.Contains(log, line) {
				t.Errorf("a container did not print %q:\n%s", line, log)
			}
		}
	}

	beside := func(container string, args ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), "docker", append([]string{
			"run", "--rm", "--label", e.label(), "--network", "container:" + container, "--cap-add", "NET_RAW", copyOf(t, testImage), "python3", "-uc",
		}, args...)...)
	}
	frames := func() (heard string, arrived, routed bool) {
		watcher := beside(listener, bridgeWatch)
		watched := lockedLog{wakeWaits: func() {}}
		watcher.Stdout = &watched
		if err := watcher.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = watcher.Process.Kill(); _ = watcher.Wait() }()
		saw := func(text string) bool {
			watched.mu.Lock()
			defer watched.mu.Unlock()
			return strings.Contains(watched.buf.String(), text)
		}
		testkit.Eventually(t, "the watcher beside the listener is up", func() bool { return saw("watching") })
		out, err := beside(caller, bridgeFrames, supervisortest.NetworkField(t, caller, "MacAddress"), supervisortest.NetworkField(t, caller, "IPAddress"),
			gateway, supervisortest.NetworkField(t, listener, "IPAddress")).CombinedOutput()
		if err != nil {
			t.Fatalf("send frames from the caller's interface: %v: %s", err, out)
		}
		if out, err := beside(caller, supervisortest.CraftedFrame, "udp", supervisortest.NetworkField(t, listener, "IPAddress"), hardwareOf(t, e.bridgeGateway(t)),
			supervisortest.NetworkField(t, caller, "IPAddress"), "own", "by way of the gateway").CombinedOutput(); err != nil || len(out) != 0 {
			t.Fatalf("send a packet for the host to route to the listener: %v: %s", err, out)
		}
		datagram, err := (&net.Dialer{}).DialContext(t.Context(), "udp4", net.JoinHostPort(supervisortest.NetworkField(t, listener, "IPAddress"), "9999"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = datagram.Close() }()
		testkit.Eventually(t, "the watcher sees what the host sends the listener", func() bool {
			_, _ = datagram.Write([]byte("from the host"))
			return saw("kind 0800")
		})
		return strings.TrimSpace(string(out)), saw("arrived from " + supervisortest.NetworkField(t, caller, "MacAddress")), saw("source " + supervisortest.NetworkField(t, caller, "IPAddress"))
	}
	if heard, arrived, routed := frames(); heard != "gateway answered other silent" || arrived || routed {
		t.Fatalf("the caller heard %q, its frames arrived at the listener: %t, and the host routed its packet there: %t; want only the gateway to answer and nothing to arrive", heard, arrived, routed)
	}

	agent.stop()
	for _, container := range []string{caller, listener} {
		inspect, err := e.docker.ContainerInspect(t.Context(), container, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		port, err := bridgePort(inspect.Container.NetworkSettings.SandboxKey)
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{netlink.LinkSetIsolated(port, false), netlink.LinkSetLearning(port, true), netlink.LinkSetFlood(port, true)} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if heard, arrived, routed := frames(); heard != "gateway answered other answered" || !arrived || routed {
		t.Fatalf("with their ports as Docker made them the caller heard %q, its frames arrived: %t, and the host routed its packet: %t; this test needs the frames to cross and the host still to route nothing", heard, arrived, routed)
	}
	e.startAgent()
	e.session().phase(t, callerID, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	testkit.Eventually(t, "the adopted containers are isolated again", func() bool {
		heard, arrived, routed := frames()
		return heard == "gateway answered other silent" && !arrived && !routed
	})
}

const databaseReach = `
import socket, sys, time
def reached(target):
    host, port = target.rsplit(":", 1)
    try:
        socket.create_connection((host, int(port)), timeout=3).close()
    except TimeoutError:
        return "dropped"
    except OSError as error:
        return type(error).__name__
    return "open"
print("reach", " ".join(reached(target) for target in sys.argv[1:]), "end", flush=True)
while "primary.db.internal" not in open("/etc/hosts").read():
    time.sleep(0.05)
conn = socket.create_connection(("primary.db.internal", 8000), timeout=30)
conn.sendall(b"GET / HTTP/1.0\r\n\r\n")
reply = b""
while chunk := conn.recv(65536):
    reply += chunk
print("the primary answered", reply.split(b"\r\n")[0].decode(), flush=True)
`

func TestADatabaseHostsContainersSendOnlyToPods(t *testing.T) {
	t.Parallel()
	reachFromHost(t, true, "reach dropped dropped dropped dropped dropped dropped end")
}

func TestAGeneralHostsWorkloadsReachATargetThatIsNotTheirHost(t *testing.T) {
	t.Parallel()
	reachFromHost(t, false, "reach open open open open ConnectionRefusedError end")
}

func awayTargets(t *testing.T, label string, addresses ...string) []string {
	t.Helper()
	run := func(name string, args ...string) {
		if out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
	}
	server := strings.TrimSpace(testkit.MustDocker(t, "run", "-d", "-q", "--rm", "--network", "none", "--label", label,
		copyOf(t, platformimages.Mount), "httpd", "-f", "-p", "80"))
	t.Cleanup(func() { _, _ = testkit.Docker(t, "rm", "-f", server) })
	namespace := strings.TrimSpace(testkit.MustDocker(t, "inspect", "-f", "{{.State.Pid}}", server))
	inside := func(args ...string) { run("nsenter", append([]string{"-t", namespace, "-n", "ip"}, args...)...) }
	id := uuid.New()
	near, far := "lcn"+id.String()[:8], "lcf"+id.String()[:8]
	run("ip", "link", "add", near, "type", "veth", "peer", "name", far)
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "ip", "link", "del", near).Run() })
	run("ip", "link", "set", far, "netns", namespace)
	run("ip", "link", "set", near, "up")
	inside("link", "set", far, "up")
	run("ip", "addr", "add", fmt.Sprintf("192.0.2.%d/32", 1+id[0]%250), "dev", near)
	inside("route", "add", "default", "dev", far)
	var targets []string
	for _, address := range addresses {
		inside("addr", "add", address+"/32", "dev", far)
		run("ip", "route", "add", address+"/32", "dev", near)
		targets = append(targets, net.JoinHostPort(address, "80"))
	}
	return targets
}

func reachFromHost(t *testing.T, databaseHost bool, want string) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	primaryHost := newEnv(t)
	targets := []string{net.JoinHostPort(startTargetServer(t, primaryHost.label()), "80")}
	away := uuid.New()
	targets = append(targets, awayTargets(t, primaryHost.label(),
		fmt.Sprintf("169.254.%d.%d", 1+away[1]%250, 1+away[2]%250),
		fmt.Sprintf("10.255.%d.%d", away[3], 1+away[4]%250),
		fmt.Sprintf("198.51.100.%d", 1+away[5]%250),
	)...)
	targets = append(targets, net.JoinHostPort(primaryHost.bridgeGateway(t).String(), port))
	if databaseHost {
		targets = append(targets, net.JoinHostPort(hostproto.StorageForwardAddress().String(), port))
	}

	primaryHost.startAgent(func(cfg *Config) { cfg.DatabaseHost = databaseHost })
	primarySession := primaryHost.session()
	pod := &hostproto.PodWorkload{Command: []string{"python3", "-m", "http.server", "--bind", "127.0.0.1", "8000"}}
	if databaseHost {
		pod = databasePod(pod.GetCommand()...)
	}
	pod.Ports = []int32{8000}
	primary := primaryHost.podCommand(pod)
	primaryID := primary.GetStart().GetContainerId()
	primarySession.send(t, primary)
	primarySession.phase(t, primaryID, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	if got := primaryHost.server.data.forward(t, portHead(primaryID, 8000, "/"), ""); got.status != http.StatusOK {
		t.Fatalf("the edge's request to the primary got %+v; want 200", got)
	}

	e := newEnv(t)
	relay := &podHost{data: primaryHost.server.data, container: &container{id: primaryID}, port: 8000}
	e.server.data.pods.Store(newPodServer(relay, &hostproto.PodRoute{ContainerId: primaryID}))
	firstReport := make(chan string, 1)
	e.server.mu.Lock()
	e.server.onNodeReport = func(r *hostproto.DatabaseNodeReport) {
		select {
		case firstReport <- e.egressFilter(r.GetContainerId()):
		default:
		}
	}
	e.server.mu.Unlock()
	e.startAgent(func(cfg *Config) { cfg.DatabaseHost = databaseHost })
	session := e.session()
	reacher := &hostproto.PodWorkload{Command: append([]string{"python3", "-c", databaseReach}, targets...)}
	if databaseHost {
		reacher = databasePod(reacher.GetCommand()...)
	}
	start := e.podCommand(reacher)
	start.GetStart().StorageEndpoints = []string{net.JoinHostPort("platform.store.test", port)}
	id := start.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"primary.db.internal": "198.18.0.9"}, id))
	session.send(t, start)
	waitLog(t, e.server, id, "the primary answered")
	log := e.server.containerLog(id)
	for _, line := range []string{"the primary answered HTTP/1.0 200 OK", want} {
		if !strings.Contains(log, line) {
			t.Errorf("the container printed\n%s\nwant %q", log, line)
		}
	}
	if databaseHost {
		if filter := <-firstReport; filter != "held" {
			t.Errorf("the supervisor's first report reached the server while the container's egress filter was %s", filter)
		}
	}
}

func (e *env) egressFilter(container string) string {
	inspect, err := e.docker.ContainerInspect(context.Background(), "lazycloud-"+container, client.ContainerInspectOptions{})
	if err != nil || inspect.Container.State == nil {
		return fmt.Sprintf("unreadable: %v", err)
	}
	namespace, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", inspect.Container.State.Pid))
	if err != nil {
		return err.Error()
	}
	defer func() { _ = namespace.Close() }()
	conn, err := nftables.New(nftables.WithNetNSFd(int(namespace.Fd())))
	if err != nil {
		return err.Error()
	}
	tables, err := conn.ListTablesOfFamily(nftables.TableFamilyNetdev)
	if err != nil {
		return err.Error()
	}
	if slices.ContainsFunc(tables, func(table *nftables.Table) bool { return table.Name == "lazycloud" }) {
		return "held"
	}
	return "absent"
}
