package supervisortest

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// NetworkField is a field of the container's one Docker network, such as
// IPAddress or MacAddress.
func NetworkField(t *testing.T, container, field string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{."+field+"}}{{end}}", container).Output()
	if err != nil {
		t.Fatal(imagefstest.WithStderr(err))
	}
	return strings.TrimSpace(string(out))
}

// Arrived waits until the container has logged line and returns its log.
func Arrived(t *testing.T, container, line string) string {
	t.Helper()
	var logs []byte
	testkit.Eventually(t, fmt.Sprintf("%q arrives at %s", line, container), func() bool {
		logs, _ = exec.CommandContext(t.Context(), "docker", "logs", container).Output()
		return strings.Contains(string(logs), line)
	})
	return string(logs)
}

// FrameLogger prints "listening" once nothing sent to it is lost, then a line
// for each ARP frame and each UDP datagram to port 9999 that reaches the
// container it runs in: "arp <sender hardware> <sender address>" and "udp
// <source address> <payload>". Each line is one write: a datagram follows the
// ARP exchange that found its way at once, and two threads print them.
const FrameLogger = `import os, socket, threading
def line(*words):
    os.write(1, (" ".join(words) + "\n").encode())
a = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0806))
def arps():
    while True:
        frame = a.recv(100)
        line("arp", frame[22:28].hex(":"), socket.inet_ntoa(frame[28:32]))
threading.Thread(target=arps, daemon=True).start()
u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
u.bind(("0.0.0.0", 9999))
line("listening")
while True:
    data, addr = u.recvfrom(100)
    line("udp", addr[0], data.decode())
`

// CraftedFrame sends one frame from eth0 with the sender it is told: an ARP
// request, or a UDP datagram to port 9999. Its arguments are the kind, "arp"
// or "udp", the destination's address and hardware address, and the
// sender's, where "own" is the interface's hardware address, and the
// payload.
const CraftedFrame = `import socket, struct, sys
kind, dst_ip, dst_mac, src_ip, src_mac, payload = sys.argv[1:7]
mac = lambda m: bytes.fromhex(m.replace(":", ""))
sock = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
sock.bind(("eth0", 0))
own = sock.getsockname()[4]
sender = own if src_mac == "own" else mac(src_mac)
if kind == "arp":
    arp = struct.pack("!HHBBH", 1, 0x0800, 6, 4, 1) + sender + socket.inet_aton(src_ip) + bytes(6) + socket.inet_aton(dst_ip)
    frame = b"\xff" * 6 + own + b"\x08\x06" + arp
else:
    payload = payload.encode()
    udp = struct.pack("!HHHH", 40000, 9999, 8 + len(payload), 0) + payload
    ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(udp), 1, 0, 64, 17, 0, socket.inet_aton(src_ip), socket.inet_aton(dst_ip))
    total = sum(struct.unpack("!10H", ip))
    total = (total & 0xFFFF) + (total >> 16)
    ip = ip[:10] + struct.pack("!H", ~total & 0xFFFF) + ip[12:]
    frame = mac(dst_mac) + sender + b"\x08\x00" + ip + udp
try:
    sock.send(frame)
except OSError as e:
    print("send:", e)
`
