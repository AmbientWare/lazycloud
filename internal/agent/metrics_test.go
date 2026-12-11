//go:build hostruntime

package agent

import (
	"bytes"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/uuid"
	"github.com/vishvananda/netlink"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const egressSender = `
import socket
socket.create_server(("0.0.0.0", 8000)).accept()
udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
for address in ("10.1.2.3", "100.64.1.1", "169.254.169.254", "172.16.5.5", "192.168.7.7", "198.18.0.9"):
    for _ in range(20):
        udp.sendto(b"p" * 1000, (address, 9))
for _ in range(10):
    udp.sendto(b"x" * 1000, ("203.0.113.7", 9))
for _ in range(10):
    udp.sendto(b"s" * 1000, ("203.0.113.9", 9))
print("sent", flush=True)
`

const (
	// A datagram of 1000 bytes is 1028 on the wire: IPv4 and UDP headers.
	publicEgressBytes = 10 * 1028
	storageAddress    = "203.0.113.9"
)

// storageExcluded reports whether an agent of this process leaves address
// out of its egress count.
func storageExcluded(t *testing.T, address netip.Addr) bool {
	t.Helper()
	conn, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	tables, err := conn.ListTablesOfFamily(nftables.TableFamilyIPv4)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if !strings.HasPrefix(table.Name, bridgeTablePrefix+strconv.Itoa(os.Getpid())+"-") {
			continue
		}
		set, err := conn.GetSetByName(table, "storage")
		if err != nil {
			continue
		}
		elements, _ := conn.GetSetElements(set)
		for _, element := range elements {
			if bytes.Equal(element.Key, address.AsSlice()) {
				return true
			}
		}
	}
	return false
}

func TestAContainersEgressCountsOnlyWhatLeavesThePrivateNetworks(t *testing.T) {
	t.Parallel()
	// Packets to the documentation range go out a dummy interface, which
	// drops them, so nothing reaches a real network.
	dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eg" + uuid.NewString()[:8]}}
	if err := netlink.LinkAdd(dummy); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(dummy) })
	if err := netlink.LinkSetUp(dummy); err != nil {
		t.Fatal(err)
	}
	_, documentation, _ := net.ParseCIDR("203.0.113.0/24")
	if err := netlink.RouteAdd(&netlink.Route{LinkIndex: dummy.Attrs().Index, Dst: documentation}); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	e.metricsInterval = 200 * time.Millisecond
	e.startAgent()
	s := e.session()
	counted := func(id string) (*hostproto.EgressCounter, bool) {
		var last *hostproto.EgressCounter
		for _, m := range s.messages() {
			for _, c := range m.GetMetrics().GetEgress() {
				if c.GetContainerId() == id {
					last = c
				}
			}
		}
		return last, last != nil
	}
	exited := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "300"}})
	exitedID := exited.GetStart().GetContainerId()
	s.send(t, exited)
	testkit.Eventually(t, "the agent reports a counter for "+exitedID, func() bool { _, ok := counted(exitedID); return ok })
	s.send(t, stopCommand(exitedID, 0))
	s.phase(t, exitedID, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	// The server names the platform's storage at an address of the
	// documentation range, and the host holds no storage grant. What a
	// container sends there is not egress.
	s.send(t, &hostproto.ServerMessage{Body: &hostproto.ServerMessage_InternalNetworks{InternalNetworks: &hostproto.InternalNetworks{
		StorageHosts: []string{storageAddress},
	}}})
	testkit.Eventually(t, "the egress count leaves out the platform's storage", func() bool {
		return storageExcluded(t, netip.MustParseAddr(storageAddress))
	})
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", egressSender}})
	id := start.GetStart().GetContainerId()
	s.send(t, start)
	s.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	testkit.Eventually(t, "the agent reports a counter for "+id, func() bool { _, ok := counted(id); return ok })
	sender := net.JoinHostPort(e.bridgeAddress(t, id).String(), strconv.Itoa(8000))
	testkit.Eventually(t, "the container's sender listens on "+sender, func() bool {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", sender)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	waitLog(t, e.server, id, "sent")
	testkit.Eventually(t, "the counter of "+id+" holds what it sent past the private networks", func() bool {
		c, _ := counted(id)
		if c.GetBytes() > publicEgressBytes {
			t.Fatalf("the container's counter holds %d bytes; it sent %d past the private networks", c.GetBytes(), publicEgressBytes)
		}
		return c.GetBytes() == publicEgressBytes
	})
	if c, _ := counted(id); uuid.MustParse(c.GetCounterId()).Version() != 7 {
		t.Fatalf("the counter id %s is not time-ordered", c.GetCounterId())
	}
}

const (
	heldMemoryBytes = 128 << 20
	memoryHolder    = `
import os, time
block = os.urandom(1 << 20)
in_the_process = bytearray(block * 96)
with open("/dev/shm/held", "wb") as shared:
    shared.write(block * 32)
if os.fork() == 0:
    time.sleep(600)
print("forked", flush=True)
time.sleep(600)
`
)

func TestAContainersMemorySampleHoldsWhatItHoldsAfterAFork(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.metricsInterval = 200 * time.Millisecond
	e.startAgent()
	s := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"python3", "-c", memoryHolder}})
	id := start.GetStart().GetContainerId()
	s.send(t, start)
	s.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	waitLog(t, e.server, id, "forked")
	// The kernel's memory counters trail the fork by a few seconds.
	const settled = 25
	forkedAt := len(s.messages())
	var last *hostproto.ContainerSample
	testkit.Eventually(t, "samples of "+id+" taken after it forked", func() bool {
		taken := 0
		for _, m := range s.messages()[forkedAt:] {
			for _, sample := range m.GetMetrics().GetSamples() {
				if sample.GetContainerId() == id {
					taken, last = taken+1, sample
				}
			}
		}
		return taken >= settled
	})
	if last.GetMemoryRssBytes() < heldMemoryBytes {
		t.Fatalf("a container holding %d bytes after a fork is sampled at %d", heldMemoryBytes, last.GetMemoryRssBytes())
	}
}

func TestAgentSamplesAContainerUntilItExits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.metricsInterval = 200 * time.Millisecond
	e.startAgent()
	s := e.session()
	other := e.startReady(s, 1)
	id := e.startReady(s, 1)
	var samples []*hostproto.ContainerSample
	testkit.Eventually(t, "three samples of "+id+" show processor time", func() bool {
		e.completion(e.task(id, `{"args": ["total", [1]]}`))
		samples = nil
		var cpu uint64
		for _, m := range s.messages() {
			for _, sample := range m.GetMetrics().GetSamples() {
				if sample.GetContainerId() == id {
					samples = append(samples, sample)
					cpu += sample.GetCpuUsageUsec()
				}
			}
		}
		return len(samples) >= 3 && cpu > 0
	})
	for _, sample := range samples {
		if sample.GetMemoryRssBytes() < 1<<20 {
			t.Fatalf("sample %v", sample)
		}
	}

	s.send(t, stopCommand(id, 5))
	s.phase(t, id, exited)
	var afterExit []*hostproto.ContainerMetrics
	s.await(t, "two metrics reports, which "+other+" keeps coming, after the exit of "+id, func() bool {
		afterExit = nil
		gone := false
		for _, m := range s.received {
			if r := m.GetContainer(); r.GetContainerId() == id && r.GetPhase() == exited {
				gone = true
			}
			if gone && m.GetMetrics() != nil {
				afterExit = append(afterExit, m.GetMetrics())
			}
		}
		return len(afterExit) >= 2
	})
	takenAfterExit := afterExit[1]
	for _, sample := range takenAfterExit.GetSamples() {
		if sample.GetContainerId() == id {
			t.Fatalf("an exited container was sampled: %v", sample)
		}
	}
}
