//go:build hostruntime

package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/nftables"
	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/supervisor/supervisortest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// tablesKeeping names the bridge tables of a family whose set holds an
// element that starts with key.
func tablesKeeping(t *testing.T, family nftables.TableFamily, set string, key []byte) []string {
	t.Helper()
	conn, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	tables, err := conn.ListTablesOfFamily(family)
	if err != nil {
		t.Fatal(err)
	}
	var keeping []string
	for _, table := range tables {
		if !strings.HasPrefix(table.Name, bridgeTablePrefix) {
			continue
		}
		held, err := conn.GetSetByName(table, set)
		if err != nil {
			continue
		}
		// A table another test's agent removes meanwhile has no elements to read.
		elements, err := conn.GetSetElements(held)
		if err != nil {
			continue
		}
		if slices.ContainsFunc(elements, func(e nftables.SetElement) bool { return bytes.HasPrefix(e.Key, key) }) {
			keeping = append(keeping, table.Name)
		}
	}
	return keeping
}

// tableHolds reports whether a bridge table's set holds an element that
// starts with the container's address: "pods" for the pod addresses redirected
// for it, "containers" for the containers kept from the host.
func tableHolds(t *testing.T, name string, address netip.Addr) bool {
	t.Helper()
	return len(tablesKeeping(t, nftables.TableFamilyIPv4, name, address.AsSlice())) > 0
}

func bridgeTables(t *testing.T, family nftables.TableFamily, prefix string) []string {
	t.Helper()
	conn, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	tables, err := conn.ListTablesOfFamily(family)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, table := range tables {
		if strings.HasPrefix(table.Name, prefix) {
			names = append(names, table.Name)
		}
	}
	return names
}

// staleTable leaves the table of an agent whose process is gone.
func staleTable(t *testing.T) string {
	t.Helper()
	gone := exec.CommandContext(t.Context(), "true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	stale := fmt.Sprintf("%s%d-0-%s", bridgeTablePrefix, gone.Process.Pid, uuid.NewString()[:8])
	conn, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: stale})
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
	return stale
}

// changeElements adds or removes key in set of every bridge table of the
// family that this process's agents hold.
func changeElements(t *testing.T, family nftables.TableFamily, tables []string, set string, key []byte, add bool) {
	t.Helper()
	conn, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range tables {
		held, err := conn.GetSetByName(&nftables.Table{Family: family, Name: name}, set)
		if err != nil {
			t.Fatal(err)
		}
		change := conn.SetDeleteElements
		if add {
			change = conn.SetAddElements
		}
		if err := change(held, []nftables.SetElement{{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
}

// echoListener answers each connection with what it receives and counts them.
func echoListener(t *testing.T, network, address string) (string, func() int32) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
			}()
		}
	}()
	return listener.Addr().String(), accepted.Load
}

// said waits until the container's script has written a line that starts
// with prefix and returns that line.
func said(t *testing.T, container, prefix string) string {
	t.Helper()
	var line string
	testkit.Eventually(t, fmt.Sprintf("the container writes %q", prefix), func() bool {
		out, _ := testkit.Docker(t, "exec", container, "cat", "/tmp/said")
		for written := range strings.Lines(out) {
			if strings.HasPrefix(written, prefix) {
				line = strings.TrimSpace(written)
				return true
			}
		}
		return false
	})
	return line
}

const hostHold = `
import os, socket, sys, time
def said(line):
    with open("/tmp/said", "a") as out:
        out.write(line + "\n")
def wait(path):
    while not os.path.exists(path):
        time.sleep(0.05)
wait("/tmp/open")
conn = socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=5)
conn.sendall(b"ping")
said("first " + conn.recv(4).decode())
wait("/tmp/again")
try:
    conn.sendall(b"ping")
    said("then " + (conn.recv(4).decode() or "closed"))
except ConnectionResetError:
    said("then reset")
except OSError as error:
    said("then " + type(error).__name__)
time.sleep(600)
`

func TestAnAdoptedContainerKeepsNoConnectionItOpenedToItsHostAndOpensNone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.startAgent()
	session := e.session()
	control, _ := echoListener(t, "tcp4", netip.AddrPortFrom(e.bridgeGateway(t), 0).String())
	host, port, _ := net.SplitHostPort(control)
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", hostHold, host, port}})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	address := e.bridgeAddress(t, id)
	first.stop()
	// The container of an agent whose release kept none from its host: no
	// table holds its address.
	changeElements(t, nftables.TableFamilyIPv4, tablesKeeping(t, nftables.TableFamilyIPv4, "containers", address.AsSlice()), "containers", address.AsSlice(), false)
	name := "lazycloud-" + id
	testkit.MustDocker(t, "exec", name, "touch", "/tmp/open")
	if got := said(t, name, "first "); got != "first ping" {
		t.Fatalf("a container no table keeps wrote %q; want its host's port open", got)
	}

	e.startAgent()
	e.session()
	testkit.Eventually(t, "the next agent keeps the container it adopted from the host", func() bool {
		return tableHolds(t, "containers", address)
	})
	testkit.MustDocker(t, "exec", name, "touch", "/tmp/again")
	if got := said(t, name, "then "); got != "then reset" {
		t.Fatalf("the connection the container opened before it was kept wrote %q; want it reset", got)
	}
	if out, err := testkit.Docker(t, "exec", name, "python3", "-c", strayConnect, "adopted", control); err != nil || !strings.Contains(out, "adopted refused") {
		t.Fatalf("the adopted container printed %q, %v; want its host's port refused", out, err)
	}
}

func TestABridgeTableRemovedUnderItsAgentIsInstalledAgainWithItsContainers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	control, _ := echoListener(t, "tcp4", netip.AddrPortFrom(e.bridgeGateway(t), 0).String())
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	id := start.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	address := e.bridgeAddress(t, id)
	testkit.Eventually(t, "the table redirects the container's pod address", func() bool { return tableHolds(t, "pods", address) })
	conn, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	// A firewall reload that flushes every table takes the agent's with it.
	for _, name := range tablesKeeping(t, nftables.TableFamilyIPv4, "pods", address.AsSlice()) {
		for _, family := range bridgeTableFamilies() {
			conn.DelTable(&nftables.Table{Family: family, Name: name})
		}
	}
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the agent's table is back and redirects the container's pod address", func() bool {
		return tableHolds(t, "pods", address)
	})
	if out, err := testkit.Docker(t, "exec", "lazycloud-"+id, "python3", "-c", strayConnect, "kept", control); err != nil || !strings.Contains(out, "kept refused") {
		t.Fatalf("the container printed %q, %v; want its host's port refused again", out, err)
	}
}

const reachOverIPv6 = `
import socket, sys, time
def reached():
    conn = socket.socket(socket.AF_INET6, socket.SOCK_STREAM)
    conn.settimeout(3)
    try:
        conn.connect((sys.argv[1], int(sys.argv[2]), 0, socket.if_nametoindex("eth0")))
    except ConnectionRefusedError:
        return "refused"
    except OSError:
        return ""
    return "open"
# The interface's own address is not usable until the kernel has found no
# other holder of it.
for attempt in range(100):
    if result := reached():
        break
    time.sleep(0.2)
print("ipv6", result or "dropped", flush=True)
`

// sendsOverIPv6 turns IPv6 on in a container. Docker turns it off on the
// interface of a container whose bridge it gave no IPv6 subnet, and only one
// that holds the host's privilege over the container's network turns it on.
func sendsOverIPv6(t *testing.T, e *env, name string) {
	t.Helper()
	inspect, err := e.docker.ContainerInspect(t.Context(), name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"net.ipv6.conf.all.disable_ipv6=0", "net.ipv6.conf.eth0.disable_ipv6=0"} {
		if out, err := exec.CommandContext(t.Context(), "nsenter", "-t", strconv.Itoa(inspect.Container.State.Pid), "-n",
			"sysctl", "-w", setting).CombinedOutput(); err != nil {
			t.Fatalf("turn IPv6 on in %s: %v: %s", name, err, out)
		}
	}
}

// bridgeIPv6 returns the address the container bridge answers at over IPv6.
// The bridge takes one only while a container is on it, and only with IPv6
// on, which a Docker that gave the bridge no IPv6 subnet may have turned off.
func bridgeIPv6(t *testing.T) netip.Addr {
	t.Helper()
	const setting = "/proc/sys/net/ipv6/conf/docker0/disable_ipv6"
	was, err := os.ReadFile(setting)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(was)) != "0" {
		if err := os.WriteFile(setting, []byte("0"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.WriteFile(setting, was, 0o644) })
	}
	var gateway netip.Addr
	testkit.Eventually(t, "the container bridge has an IPv6 address", func() bool {
		bridge, err := net.InterfaceByName("docker0")
		if err != nil {
			return false
		}
		addresses, err := bridge.Addrs()
		if err != nil {
			return false
		}
		for _, address := range addresses {
			if prefix, err := netip.ParsePrefix(address.String()); err == nil && prefix.Addr().Is6() && prefix.Addr().IsLinkLocalUnicast() {
				gateway = prefix.Addr()
			}
		}
		return gateway.IsValid()
	})
	return gateway
}

func TestAContainerReachesNoPortOfItsHostOverIPv6(t *testing.T) {
	t.Parallel()
	if imagefstest.OCIRuntime() != runtimeRunc {
		t.Skip("a sandboxed container's network stack takes no IPv6 address once it runs, so nothing in it sends over IPv6")
	}
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	control, _ := echoListener(t, "tcp6", "[::]:0")
	_, port, _ := net.SplitHostPort(control)
	var reach []string

	// The machine's other containers keep the reach they had: the table of
	// an agent this test process stopped may still keep the hardware
	// address Docker gives the next container at an address.
	stray := ""
	for range 64 {
		name := "lazycloud-stray-" + uuid.NewString()[:8]
		testkit.MustDocker(t, "run", "-d", "--name", name, "--label", e.label(), copyOf(t, testImage), "sleep", "600")
		t.Cleanup(func() { _, _ = testkit.Docker(t, "rm", "-f", name) })
		sendsOverIPv6(t, e, name)
		if reach == nil {
			reach = []string{"python3", "-c", reachOverIPv6, bridgeIPv6(t).String(), port}
		}
		hardware, err := net.ParseMAC(supervisortest.NetworkField(t, name, "MacAddress"))
		if err != nil {
			t.Fatal(err)
		}
		if len(tablesKeeping(t, nftables.TableFamilyIPv6, "hardware", hardware)) == 0 {
			stray = name
			break
		}
	}
	if stray == "" {
		t.Fatal("Docker gave a container no hardware address that no agent's table keeps")
	}
	if out, err := testkit.Docker(t, append([]string{"exec", stray}, reach...)...); err != nil || !strings.Contains(out, "ipv6 open") {
		t.Fatalf("a container that is not the agent's printed %q, %v; want the host's port open over IPv6", out, err)
	}

	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	sendsOverIPv6(t, e, "lazycloud-"+id)
	if out, err := testkit.Docker(t, append([]string{"exec", "lazycloud-" + id}, reach...)...); err != nil || !strings.Contains(out, "ipv6 refused") {
		t.Fatalf("the agent's container printed %q, %v; want the host's port refused over IPv6", out, err)
	}
}

func TestTheKernelTakesTheTablesAnAgentInstallsAndTheProbeLeavesNone(t *testing.T) {
	t.Parallel()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	if check := bridgeTableCheck(t.Context(), docker); !check.GetOk() {
		t.Fatalf("the check failed on a host the agent runs on: %s", check.GetMessage())
	}
	// Every agent of this process probes as it starts, and its tables show
	// while the kernel takes them, so the probe looked for is this one.
	bridge, err := bridgeOf(t.Context(), docker, dockerBridge)
	if err != nil {
		t.Fatal(err)
	}
	name := "lazycloud-probe-" + uuid.NewString()
	if err := probeBridgeFilter(name, bridge); err != nil {
		t.Fatal(err)
	}
	for _, family := range bridgeTableFamilies() {
		if left := bridgeTables(t, family, name); len(left) > 0 {
			t.Fatalf("the probe left %v", left)
		}
	}
}

func TestAPodAddressTheTableDidNotTakeIsTriedAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	id := start.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	address := e.bridgeAddress(t, id)
	redirected := func(pod string) []byte {
		return podPair{container: address, pod: netip.MustParseAddr(pod)}.key()
	}
	holds := func(pod string) bool {
		return len(tablesKeeping(t, nftables.TableFamilyIPv4, "pods", redirected(pod))) > 0
	}
	testkit.Eventually(t, "the table redirects the container's pod address", func() bool { return holds("198.18.0.7") })
	// Without the element the agent's next update removes, the kernel
	// refuses that update whole.
	tables := tablesKeeping(t, nftables.TableFamilyIPv4, "pods", redirected("198.18.0.7"))
	changeElements(t, nftables.TableFamilyIPv4, tables, "pods", redirected("198.18.0.7"), false)
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.8"}, id))
	testkit.Eventually(t, "the agent's update of the table fails", func() bool {
		return e.logged("updating the bridge table failed") != ""
	})
	changeElements(t, nftables.TableFamilyIPv4, tables, "pods", redirected("198.18.0.7"), true)
	testkit.Eventually(t, "the table redirects the pod's new address with no further change from the server", func() bool {
		return holds("198.18.0.8") && !holds("198.18.0.7")
	})
	testkit.Eventually(t, "the container's hosts file names the pod's new address", func() bool {
		hosts, _ := testkit.Docker(t, "exec", "lazycloud-"+id, "cat", "/etc/hosts")
		return strings.Contains(hosts, "198.18.0.8")
	})
}

func TestARemovedMachinesAgentLeavesNoTable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	id := start.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	address := e.bridgeAddress(t, id)
	// Only a running agent's table redirects: the tables of agents this
	// test process stopped stay, and may keep the container's address.
	var own []string
	testkit.Eventually(t, "the agent's table redirects its container's pod address", func() bool {
		own = tablesKeeping(t, nftables.TableFamilyIPv4, "pods", address.AsSlice())
		return len(own) == 1
	})
	e.server.revoke()
	session.end()
	if err := a.exited(t); err == nil {
		t.Fatal("the agent of a removed machine ran on")
	}
	for _, family := range bridgeTableFamilies() {
		if left := bridgeTables(t, family, own[0]); len(left) > 0 {
			t.Fatalf("the removed machine's agent left its table in family %d", family)
		}
	}
	if _, err := e.docker.ContainerInspect(context.Background(), "lazycloud-"+id, client.ContainerInspectOptions{}); err == nil {
		t.Fatal("the removed machine's agent left its container")
	}
}

func TestAnAgentThatStopsKeepingNoContainerLeavesNoTable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	id := start.GetStart().GetContainerId()
	session.send(t, podNames(map[string]string{"db.shop.internal": "198.18.0.7"}, id))
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	address := e.bridgeAddress(t, id)
	var own []string
	testkit.Eventually(t, "the agent's table redirects its container's pod address", func() bool {
		own = tablesKeeping(t, nftables.TableFamilyIPv4, "pods", address.AsSlice())
		return len(own) == 1
	})
	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	a.stop()
	for _, family := range bridgeTableFamilies() {
		if left := bridgeTables(t, family, own[0]); len(left) > 0 {
			t.Fatalf("an agent whose last container had exited left its table in family %d", family)
		}
	}
}
