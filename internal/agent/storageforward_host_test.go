//go:build hostruntime

package agent

import (
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic/traffictest"
)

func onlyAddress(address netip.Addr) *net.IPNet {
	return &net.IPNet{IP: address.AsSlice(), Mask: net.CIDRMask(32, 32)}
}

func awayListener(t *testing.T, address, near netip.Addr) net.Listener {
	t.Helper()
	suffix := uuid.NewString()[:8]
	here, there := "sh"+suffix, "st"+suffix
	type entered struct {
		namespace int
		err       error
	}
	type listening struct {
		listener net.Listener
		err      error
	}
	in, joined, out := make(chan entered, 1), make(chan struct{}), make(chan listening, 1)
	go func() {
		// The thread is in the namespace from here on and ends with the
		// goroutine, which never unlocks it.
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			in <- entered{err: err}
			return
		}
		namespace, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		in <- entered{namespace: namespace, err: err}
		select {
		case <-joined:
		case <-t.Context().Done():
			return
		}
		listener, err := func() (net.Listener, error) {
			loopback, err := netlink.LinkByName("lo")
			if err != nil {
				return nil, err
			}
			if err := netlink.LinkSetUp(loopback); err != nil {
				return nil, err
			}
			link, err := netlink.LinkByName(there)
			if err != nil {
				return nil, err
			}
			if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: onlyAddress(address)}); err != nil {
				return nil, err
			}
			if err := netlink.LinkSetUp(link); err != nil {
				return nil, err
			}
			everywhere := &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
			if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Scope: netlink.SCOPE_LINK, Dst: everywhere}); err != nil {
				return nil, err
			}
			return (&net.ListenConfig{}).Listen(t.Context(), "tcp4", netip.AddrPortFrom(address, 0).String())
		}()
		out <- listening{listener: listener, err: err}
	}()
	inside := <-in
	if inside.err != nil {
		t.Fatalf("make a network namespace: %v", inside.err)
	}
	t.Cleanup(func() { _ = unix.Close(inside.namespace) })
	link := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: here}, PeerName: there, PeerNamespace: netlink.NsFd(inside.namespace)}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: onlyAddress(near)}); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Scope: netlink.SCOPE_LINK, Dst: onlyAddress(address)}); err != nil {
		t.Fatal(err)
	}
	close(joined)
	made := <-out
	if made.err != nil {
		t.Fatalf("listen in the network namespace: %v", made.err)
	}
	t.Cleanup(func() { _ = made.listener.Close() })
	return made.listener
}

func machineResolves(t *testing.T, address netip.Addr, names ...string) {
	t.Helper()
	mark := " # " + t.Name()
	edit := func(change func(lines []string) []string) {
		hosts, err := os.OpenFile("/etc/hosts", os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = hosts.Close() }()
		if err := unix.Flock(int(hosts.Fd()), unix.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		held, err := io.ReadAll(hosts)
		if err != nil {
			t.Fatal(err)
		}
		lines := change(strings.Split(strings.TrimRight(string(held), "\n"), "\n"))
		if err := hosts.Truncate(0); err != nil {
			t.Fatal(err)
		}
		if _, err := hosts.WriteAt([]byte(strings.Join(lines, "\n")+"\n"), 0); err != nil {
			t.Fatal(err)
		}
	}
	edit(func(lines []string) []string {
		for _, name := range names {
			lines = append(lines, address.String()+" "+name+mark)
		}
		return lines
	})
	t.Cleanup(func() {
		edit(func(lines []string) []string {
			return slices.DeleteFunc(lines, func(line string) bool { return strings.HasSuffix(line, mark) })
		})
	})
	for _, name := range names {
		testkit.Eventually(t, "the machine resolves "+name, func() bool {
			found, err := net.DefaultResolver.LookupNetIP(t.Context(), "ip4", name)
			return err == nil && slices.ContainsFunc(found, func(a netip.Addr) bool { return a.Unmap() == address })
		})
	}
}

const storeClient = `
import os, signal, socket, ssl, time
port = int(os.environ["STORE_PORT"])
context = ssl.create_default_context(cadata=os.environ["STORE_CERTIFICATE"])
body = b"a" * (1 << 20)
def put(address, name):
    try:
        raw = socket.create_connection((address, port), timeout=10)
        store = context.wrap_socket(raw, server_hostname=name)
        head = "PUT /object HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n" % (name, len(body))
        store.sendall(head.encode() + body)
        reply = b""
        while chunk := store.recv(65536):
            reply += chunk
        return reply.split(b"\r\n\r\n", 1)[1].decode()
    except OSError as error:
        return type(error).__name__
`

const storageSender = storeClient + `
print("platform at", socket.gethostbyname("platform.store.test"), flush=True)
print("platform stored", put("platform.store.test", "platform.store.test"), flush=True)
print("workspace stored", put("workspace.store.test", "workspace.store.test"), flush=True)
print("customer through the forward", put(os.environ["FORWARD_ADDRESS"], "customer.store.test"), flush=True)
with socket.create_connection((os.environ["FORWARD_ADDRESS"], port), timeout=10) as plain:
    plain.sendall(b"PUT /object HTTP/1.1\r\nHost: platform.store.test\r\nContent-Length: 0\r\n\r\n")
    try:
        print("a connection that names no host got", plain.recv(1), flush=True)
    except OSError:
        pass
udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
for _ in range(10):
    udp.sendto(b"x" * 1000, (os.environ["STORE_ADDRESS"], 9))
print("sent", flush=True)
while not os.path.exists("/tmp/direct"):
    time.sleep(0.05)
print("customer direct stored", put(os.environ["STORE_ADDRESS"], "customer.store.test"), flush=True)
signal.pause()
`

func TestWhatAContainerSendsThePlatformsStorageIsCarriedByItsHostAndCountedOnlyWhenSentPastIt(t *testing.T) {
	t.Parallel()
	const platform, workspace, customer = "platform.store.test", "workspace.store.test", "customer.store.test"
	address := netip.MustParseAddr("203.0.113.200")
	listener := awayListener(t, address, netip.MustParseAddr("203.0.113.201"))
	certificate, requests := traffictest.TLSStore(t, listener, platform, workspace, customer)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	e.metricsInterval = 200 * time.Millisecond
	machineResolves(t, address, platform, workspace)
	e.startAgent()
	s := e.session()
	const sent = 1 << 20
	for _, c := range []struct {
		name           string
		checkpointable bool
	}{
		{name: "on its own network"},
		{name: "on its holder's network", checkpointable: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := len(requests())
			start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", storageSender}})
			spec := start.GetStart()
			spec.Checkpointable = c.checkpointable
			spec.StorageEndpoints = []string{net.JoinHostPort(platform, port), net.JoinHostPort(workspace, port)}
			spec.Environment["STORE_PORT"], spec.Environment["STORE_ADDRESS"] = port, address.String()
			spec.Environment["STORE_CERTIFICATE"], spec.Environment["FORWARD_ADDRESS"] = string(certificate), hostproto.StorageForwardAddress().String()
			id := spec.GetContainerId()
			s.send(t, start)
			s.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
			waitLog(t, e.server, id, "sent")
			log := e.server.containerLog(id)
			for _, want := range []string{
				"platform at " + hostproto.StorageForwardAddress().String(),
				"platform stored " + strconv.Itoa(sent),
				"workspace stored " + strconv.Itoa(sent),
			} {
				if !strings.Contains(log, want) {
					t.Fatalf("the container wrote %q; want %q in it", log, want)
				}
			}
			if got, want := requests()[before:], []traffictest.StoreRequest{{Name: platform, Bytes: sent}, {Name: workspace, Bytes: sent}}; !slices.Equal(got, want) {
				t.Fatalf("the store answered %v; want %v", got, want)
			}
			testkit.Eventually(t, "the counter of "+id+" holds only the datagrams it sent past the forward", func() bool {
				counter, _ := s.egress(id)
				if counter.GetBytes() > publicEgressBytes {
					t.Fatalf("the container's counter holds %d bytes; past the forward it sent %d", counter.GetBytes(), publicEgressBytes)
				}
				return counter.GetBytes() == publicEgressBytes
			})
			testkit.MustDocker(t, "exec", "lazycloud-"+id, "touch", "/tmp/direct")
			waitLog(t, e.server, id, "customer direct stored "+strconv.Itoa(sent))
			testkit.Eventually(t, "the counter of "+id+" holds what it sent a customer's bucket at the store's own address", func() bool {
				counter, _ := s.egress(id)
				return counter.GetBytes() >= publicEgressBytes+sent
			})
			s.send(t, stopCommand(id, 0))
			s.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
		})
	}
}

func TestOnlyAContainerStartedWithAStoreAtAnAddressOfItsHostReachesThatPortOfIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.startAgent()
	session := e.session()
	gateway := netip.AddrPortFrom(e.bridgeGateway(t), 0).String()
	store, _ := traffictest.EchoListener(t, "tcp4", gateway)
	other, _ := traffictest.EchoListener(t, "tcp4", gateway)
	with := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	with.GetStart().StorageEndpoints = []string{store}
	without := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	for _, start := range []*hostproto.ServerMessage{with, without} {
		session.send(t, start)
		session.phase(t, start.GetStart().GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	}
	reached := func(start *hostproto.ServerMessage, label string) string {
		out, _ := testkit.Docker(t, "exec", "lazycloud-"+start.GetStart().GetContainerId(), "python3", "-c", strayConnect, label, store, other)
		return strings.TrimSpace(out)
	}
	if got := reached(with, "with"); got != "with open refused" {
		t.Fatalf("the container started with the store printed %q; want the store open and the host's other port refused", got)
	}
	if got := reached(without, "without"); got != "without refused refused" {
		t.Fatalf("the container started without the store printed %q; want both of the host's ports refused", got)
	}
	first.stop()
	if got := reached(with, "away"); got != "away open refused" {
		t.Fatalf("with its agent away the container printed %q; want the store open and the host's other port refused", got)
	}
	e.startAgent()
	e.session()
	testkit.Eventually(t, "the next agent carries the adopted container's connections to the store", func() bool {
		return reached(with, "adopted") == "adopted open refused"
	})
	if got := reached(without, "without"); got != "without refused refused" {
		t.Fatalf("under the next agent the container started without the store printed %q; want both of the host's ports refused", got)
	}
}

func TestNetworkPolicyWithAnAllowListStillReachesThePlatformsStorageAndABlockReachesNone(t *testing.T) {
	t.Parallel()
	const platform = "policy.store.test"
	address := netip.MustParseAddr("203.0.113.202")
	listener := awayListener(t, address, netip.MustParseAddr("203.0.113.203"))
	certificate, requests := traffictest.TLSStore(t, listener, platform)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	machineResolves(t, address, platform)
	e.startAgent()
	s := e.session()
	const sent = 1 << 20
	stores := `print("platform stored", put("policy.store.test", "policy.store.test"), flush=True)
signal.pause()
`
	started := func(policy *hostproto.NetworkPolicy) string {
		start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", storeClient + stores}, Network: policy})
		spec := start.GetStart()
		spec.StorageEndpoints = []string{net.JoinHostPort(platform, port)}
		spec.Environment["STORE_PORT"], spec.Environment["STORE_CERTIFICATE"] = port, string(certificate)
		s.send(t, start)
		s.phase(t, spec.GetContainerId(), hostproto.ContainerPhase_CONTAINER_PHASE_READY)
		return spec.GetContainerId()
	}
	listed := started(&hostproto.NetworkPolicy{Allow: []string{"192.0.2.0/24"}})
	waitLog(t, e.server, listed, "platform stored "+strconv.Itoa(sent))
	blocked := started(&hostproto.NetworkPolicy{Block: true})
	waitLog(t, e.server, blocked, "platform stored ")
	if log := e.server.containerLog(blocked); strings.Contains(log, "platform stored "+strconv.Itoa(sent)) {
		t.Fatalf("a container with no network wrote %q", log)
	}
	if got, want := requests(), []traffictest.StoreRequest{{Name: platform, Bytes: sent}}; !slices.Equal(got, want) {
		t.Fatalf("the store answered %v; want %v", got, want)
	}
}
