//go:build hostruntime

package supervisor

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor/supervisortest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const busybox = "docker.io/library/busybox:1.37.0@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"

func dockerTest(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if _, err := testkit.Docker(t, "image", "inspect", busybox); err != nil {
		testkit.MustDocker(t, "pull", busybox)
	}
	bin, err := supervisortest.Build(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func uniqueName(prefix string) string {
	return prefix + "-" + strings.ToLower(rand.Text()[:10])
}

func runContainer(t *testing.T, args ...string) string {
	t.Helper()
	name := uniqueName("lc-supervisor-test")
	runtime := os.Getenv("LAZYCLOUD_TEST_OCI_RUNTIME")
	if runtime == "" {
		runtime = "runc"
	}
	t.Cleanup(func() { _, _ = testkit.Docker(t, "rm", "-f", name) })
	testkit.MustDocker(t, append([]string{"run", "-d", "--runtime", runtime, "--name", name}, args...)...)
	return name
}

func netfilter(t *testing.T, bin, container string) func(rules string) (string, error) {
	t.Helper()
	admin := runContainer(t, "--network", "container:"+container, "--cap-add", "NET_ADMIN",
		"-v", bin+":/supervisor:ro", busybox, "sleep", "300")
	hardware := testkit.MustDocker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.MacAddress}}{{end}}", container)
	return func(rules string) (string, error) {
		return testkit.Docker(t, "exec", admin, "/supervisor", "netfilter", `{"interfaces":["`+hardware+`"],`+rules+`}`)
	}
}

func TestNetfilterBlocksAndAllowsEgressInAContainer(t *testing.T) {
	bin := dockerTest(t)
	target := runContainer(t, busybox, "sh", "-c", "echo ok > /tmp/index.html && exec httpd -f -p 8080 -h /tmp")
	targetIP := testkit.MustDocker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", target)
	subject := runContainer(t, busybox, "sleep", "300")
	fetch := func() bool {
		out, err := testkit.Docker(t, "exec", subject, "wget", "-q", "-T", "1", "-O-", "http://"+targetIP+":8080/")
		return err == nil && out == "ok"
	}
	testkit.Eventually(t, "the target answers", fetch)
	apply := netfilter(t, bin, subject)
	steps := []struct {
		policy  string
		reaches bool
	}{
		{`{"block":true}`, false},
		{`{"block":true,"allow":["` + targetIP + `/32"]}`, true},
		{`{"allow":["10.255.255.0/24","fd00::/8"]}`, false},
		{`{"allow":["10.255.255.0/24"],"platform":["` + targetIP + `/32"]}`, true},
		{`{"block":true,"platform":["` + targetIP + `/32"]}`, false},
		{`{"block":false,"allow":[]}`, true},
	}
	for _, step := range steps {
		if out, err := apply(`"policy":` + step.policy); err != nil {
			t.Fatalf("apply %s: %v: %s", step.policy, err, out)
		}
		if step.reaches {
			testkit.Eventually(t, "the target answers with "+step.policy, fetch)
		} else if fetch() {
			t.Fatalf("with %s the target is reachable", step.policy)
		}
	}
	rawFramesAreDropped(t, bin)
}

// rawFrame sends a UDP packet in a hand-built Ethernet frame from a packet
// socket bound to an unassigned EtherType, so the kernel labels the packet
// with that protocol while the frame says IPv4.
const rawFrame = `import socket, struct, sys
dst_ip, dst_mac, src_ip, src_mac, payload = sys.argv[1:6]
payload = payload.encode()
mac = lambda m: bytes.fromhex(m.replace(":", ""))
udp = struct.pack("!HHHH", 40000, 9999, 8 + len(payload), 0) + payload
ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(udp), 1, 0, 64, 17, 0, socket.inet_aton(src_ip), socket.inet_aton(dst_ip))
total = sum(struct.unpack("!10H", ip))
total = (total & 0xFFFF) + (total >> 16)
ip = ip[:10] + struct.pack("!H", ~total & 0xFFFF) + ip[12:]
try:
    sock = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
except PermissionError:
    sys.exit("packet sockets refused")
sock.bind(("eth0", 0x88B5))
for _ in range(3):
    try:
        sock.send(mac(dst_mac) + mac(src_mac) + b"\x08\x00" + ip + udp)
    except OSError as e:
        print("send:", e)
`

// rawFramesAreDropped checks that a block also holds for frames that
// mislabel their protocol, on a runtime that offers packet sockets.
func rawFramesAreDropped(t *testing.T, bin string) {
	t.Helper()
	const python = "docker.io/library/python:3.12-slim@sha256:a6e34c598f2467ed0e9a8d349809fcd8b5c603269512df273a0bb1784edc11b1"
	if _, err := testkit.Docker(t, "image", "inspect", python); err != nil {
		testkit.MustDocker(t, "pull", python)
	}
	target := runContainer(t, python, "python3", "-uc",
		"import socket\ns = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)\ns.bind(('0.0.0.0', 9999))\nwhile True: print(s.recv(100).decode(), flush=True)")
	subject := runContainer(t, python, "sleep", "300")
	send := func(payload string) {
		out, err := testkit.Docker(t, "exec", subject, "python3", "-c", rawFrame,
			supervisortest.NetworkField(t, target, "IPAddress"), supervisortest.NetworkField(t, target, "MacAddress"), supervisortest.NetworkField(t, subject, "IPAddress"), supervisortest.NetworkField(t, subject, "MacAddress"), payload)
		if strings.Contains(out, "packet sockets refused") {
			// gVisor offers no raw sockets unless configured to.
			t.Skip("this runtime refuses packet sockets")
		}
		if err != nil {
			t.Fatalf("send a raw frame: %v: %s", err, out)
		}
	}
	apply := netfilter(t, bin, subject)
	send("open-frame")
	supervisortest.Arrived(t, target, "open-frame")
	if out, err := apply(`"policy":{"block":true}`); err != nil {
		t.Fatalf("apply the policy: %v: %s", err, out)
	}
	send("blocked-frame")
	// Frames on one path arrive in order, so once a frame sent after the
	// block lifted arrives, a blocked frame that passed would have too.
	if out, err := apply(`"policy":{"block":false}`); err != nil {
		t.Fatalf("lift the policy: %v: %s", err, out)
	}
	send("after-frame")
	if logs := supervisortest.Arrived(t, target, "after-frame"); strings.Contains(logs, "blocked-frame") {
		t.Fatal("a mislabelled raw frame passed the block")
	}
}

func TestNetfilterDropsFramesFromAnotherSender(t *testing.T) {
	bin := dockerTest(t)
	const python = "docker.io/library/python:3.12-slim@sha256:a6e34c598f2467ed0e9a8d349809fcd8b5c603269512df273a0bb1784edc11b1"
	if _, err := testkit.Docker(t, "image", "inspect", python); err != nil {
		testkit.MustDocker(t, "pull", python)
	}
	target := runContainer(t, python, "python3", "-uc", supervisortest.FrameLogger)
	subject := runContainer(t, "--cap-add", "NET_ADMIN", python, "sleep", "300")
	own := supervisortest.NetworkField(t, subject, "IPAddress")
	send := func(kind, ip, hardware, payload string) {
		if out, err := testkit.Docker(t, "exec", subject, "python3", "-c", supervisortest.CraftedFrame, kind, supervisortest.NetworkField(t, target, "IPAddress"), supervisortest.NetworkField(t, target, "MacAddress"), ip, hardware, payload); err != nil {
			t.Fatalf("send a crafted %s frame: %v: %s", kind, err, out)
		}
	}
	forged := func(n string) []string {
		ip, hardware := own[:strings.LastIndex(own, ".")+1]+"25"+n, "02:00:00:00:00:0"+n
		send("udp", ip, "own", "address"+n)
		send("udp", own, hardware, "hardware"+n)
		send("arp", ip, "own", "")
		send("arp", own, hardware, "")
		return []string{"udp " + ip + " address" + n, "udp " + own + " hardware" + n, "arp " + supervisortest.NetworkField(t, subject, "MacAddress") + " " + ip, "arp " + hardware + " " + own}
	}
	for _, line := range forged("0") {
		supervisortest.Arrived(t, target, line)
	}
	if out, err := netfilter(t, bin, subject)(`"sources":["` + own + `"]`); err != nil {
		t.Fatalf("apply the sources: %v: %s", err, out)
	}
	pinned := forged("1")
	send("udp", own, "own", "own")
	logs := supervisortest.Arrived(t, target, "udp "+own+" own")
	for _, line := range pinned {
		if strings.Contains(logs, line) {
			t.Fatalf("a frame from another sender left the container: %s", line)
		}
	}

	observer := runContainer(t, python, "python3", "-uc", supervisortest.FrameLogger)
	take := `import fcntl, socket, struct, sys
fcntl.ioctl(socket.socket(), 0x8924, struct.pack("16sH14s", b"eth0", 1, bytes.fromhex(sys.argv[1].replace(":", ""))))`
	testkit.MustDocker(t, "exec", subject, "python3", "-c", take, supervisortest.NetworkField(t, target, "MacAddress"))
	if out, err := testkit.Docker(t, "exec", subject, "python3", "-c", supervisortest.CraftedFrame, "udp", supervisortest.NetworkField(t, observer, "IPAddress"), supervisortest.NetworkField(t, observer, "MacAddress"), own, "own", "taken"); err != nil {
		t.Fatalf("send with the taken hardware address: %v: %s", err, out)
	}
	testkit.MustDocker(t, "exec", observer, "python3", "-c",
		"import socket, sys\nsocket.socket(socket.AF_INET, socket.SOCK_DGRAM).sendto(b'still-delivered', (sys.argv[1], 9999))", supervisortest.NetworkField(t, target, "IPAddress"))
	supervisortest.Arrived(t, target, "still-delivered")
	if logs, _ := testkit.Docker(t, "logs", observer); strings.Contains(logs, "taken") {
		t.Fatalf("a frame left the container with another's hardware address: %s", logs)
	}
}

func TestDevboxRootPersistsWritesAndKeepsProc(t *testing.T) {
	bin := dockerTest(t)
	dir, err := os.MkdirTemp("", "lcdevbox")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = testkit.Docker(t, "run", "--rm", "-v", dir+":/cleanup", busybox, "rm", "-rf", "/cleanup/root", "/cleanup/link")
		_ = os.RemoveAll(dir)
	})
	link, root := filepath.Join(dir, "link"), filepath.Join(dir, "root")
	for _, d := range []string{link, root} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h := &harness{t: t, socket: filepath.Join(link, "agent.sock"), server: &linkServer{conns: make(chan *linkConn, 4)}}
	h.listen()
	t.Cleanup(h.grpc.Stop)

	started := time.Now()
	name := runContainer(t, "--cap-add", "SYS_ADMIN", "--security-opt", "apparmor=unconfined",
		"-v", bin+":/opt/lazycloud/bin/supervisor:ro", "-v", link+":/run/lazycloud", "-v", root+":/lazycloud/root",
		"-e", SocketEnv+"=/run/lazycloud/agent.sock", "--entrypoint", "/opt/lazycloud/bin/supervisor", busybox)
	c := h.accept()
	c.configurePod(t, &hostproto.PodProcess{
		Root:             "/lazycloud/root",
		WorkingDirectory: "/",
		Command: []string{"sh", "-c", "echo persisted > /persisted.txt; chmod 640 /persisted.txt; ln /persisted.txt /hard.txt; " +
			"ln -s persisted.txt /soft.txt; head -1 /proc/self/status > /proc-status.txt; exec sleep 600"},
	}, "/run/lazycloud/control.sock")
	c.until(t, isReady)
	t.Logf("container start to ready with a first-use seed: %s", time.Since(started))

	testkit.Eventually(t, "the root holds the persisted file and its /proc", func() bool {
		persisted, _ := os.ReadFile(filepath.Join(root, "persisted.txt"))
		status, _ := os.ReadFile(filepath.Join(root, "proc-status.txt"))
		return string(persisted) == "persisted\n" && strings.HasPrefix(string(status), "Name:")
	})
	if _, err := os.Stat(filepath.Join(root, "bin/busybox")); err != nil {
		t.Fatalf("the root was not seeded from the image: %v", err)
	}

	socket := filepath.Join(link, "control.sock")
	ctl := &controlHarness{t: t, socket: socket, client: unixClient(socket)}
	var p apitypes.Process
	cwd := "/"
	if status, _ := ctl.do(http.MethodPost, "/processes", apitypes.ProcessRequest{
		Args: []string{"sh", "-c", "ls /; tr '\\0' ' ' < /proc/1/cmdline"}, Cwd: &cwd,
	}, &p); status != http.StatusCreated {
		t.Fatalf("start a process: %d", status)
	}
	p = ctl.wait(p.ProcessId)
	if !strings.Contains(p.Stdout, "persisted.txt") || !strings.Contains(p.Stdout, "/opt/lazycloud/bin/supervisor") {
		t.Fatalf("a process in the root sees %q (stderr %q)", p.Stdout, p.Stderr)
	}
	if status, _ := ctl.do(http.MethodPost, "/processes", apitypes.ProcessRequest{
		Args: []string{"sh", "-c", "grep -E '^(CapBnd|CapEff|NoNewPrivs)' /proc/self/status; mkdir -p /m; mount -t tmpfs none /m && echo mounted"}, Cwd: &cwd,
	}, &p); status != http.StatusCreated {
		t.Fatalf("start a process: %d", status)
	}
	p = ctl.wait(p.ProcessId)
	caps := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(p.Stdout), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok {
			caps[key] = strings.TrimSpace(value)
		}
	}
	for _, set := range []string{"CapBnd", "CapEff"} {
		bits, err := strconv.ParseUint(caps[set], 16, 64)
		if err != nil || bits&(1<<21) != 0 {
			t.Fatalf("%s is %q in the root: %s", set, caps[set], p.Stdout)
		}
	}
	if caps["NoNewPrivs"] != "1" || strings.Contains(p.Stdout, "mounted") {
		t.Fatalf("a process in the root may gain privilege: %s %s", p.Stdout, p.Stderr)
	}
	if status, _ := ctl.do(http.MethodPut, "/files/content?path=notes/rel.txt", []byte("relative"), nil); status != http.StatusNoContent {
		t.Fatalf("upload: %d", status)
	}
	if data, err := os.ReadFile(filepath.Join(root, "workspace/notes/rel.txt")); err != nil || string(data) != "relative" {
		t.Fatalf("relative upload %q %v", data, err)
	}

	var archive []byte
	if status, _ := ctl.do(http.MethodPost, "/filesystem", nil, &archive); status != http.StatusOK {
		t.Fatalf("filesystem: %d", status)
	}
	entries := map[string]*tar.Header{}
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries[header.Name] = header
		if strings.HasPrefix(header.Name, "proc/") || strings.HasPrefix(header.Name, "run/lazycloud/") || header.Name == "etc/hosts" {
			t.Fatalf("the archive holds mounted %s", header.Name)
		}
	}
	first, second, soft := entries["hard.txt"], entries["persisted.txt"], entries["soft.txt"]
	if first == nil || second == nil || soft == nil || entries["bin/busybox"] == nil || entries["workspace/notes/rel.txt"] == nil {
		t.Fatalf("archive of %d entries lacks the root's files", len(entries))
	}
	// The archive holds the first name it walks of a file as the file and
	// each later name as a link to it.
	if first.Typeflag != tar.TypeReg || first.Mode&0o777 != 0o640 || second.Typeflag != tar.TypeLink || second.Linkname != "hard.txt" {
		t.Fatalf("hard link archived as %+v and %+v", first, second)
	}
	if soft.Typeflag != tar.TypeSymlink || soft.Linkname != "persisted.txt" {
		t.Fatalf("symlink archived as %+v", soft)
	}

	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Drain{Drain: &hostproto.Drain{}}})
	if code := testkit.MustDocker(t, "wait", name); code != "0" {
		logs, _ := testkit.Docker(t, "logs", name)
		t.Fatalf("drained devbox exited %s: %s", code, logs)
	}
}

func TestDevboxRootSeedReachesTheDiskBeforeItsMarker(t *testing.T) {
	bin := dockerTest(t)
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("mkfs.ext4 is not installed")
	}
	dir := t.TempDir()
	link, root, image := filepath.Join(dir, "link"), filepath.Join(dir, "root"), filepath.Join(dir, "root.img")
	for _, d := range []string{link, root} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	command := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
	}
	command("truncate", "-s", "256M", image)
	command("mkfs.ext4", "-q", "-F", image)
	command("mount", "-o", "loop", image, root)
	t.Cleanup(func() { _ = unix.Unmount(root, 0) })

	h := &harness{t: t, socket: filepath.Join(link, "agent.sock"), server: &linkServer{conns: make(chan *linkConn, 4)}}
	h.listen()
	t.Cleanup(h.grpc.Stop)
	name := runContainer(t, "--cap-add", "SYS_ADMIN", "--security-opt", "apparmor=unconfined",
		"-v", bin+":/opt/lazycloud/bin/supervisor:ro", "-v", link+":/run/lazycloud", "-v", root+":/lazycloud/root",
		"-e", SocketEnv+"=/run/lazycloud/agent.sock", "--entrypoint", "/opt/lazycloud/bin/supervisor", busybox)
	c := h.accept()
	c.configurePod(t, &hostproto.PodProcess{Root: "/lazycloud/root", WorkingDirectory: "/", Command: []string{"sleep", "600"}}, "")
	c.until(t, isReady)

	// The journal commits the marker on its own timer; committing it now
	// and then stopping the filesystem without flushing anything more is
	// the disk lost at that moment.
	marker, err := os.Open(filepath.Join(root, seededMarker))
	if err != nil {
		t.Fatalf("the seeded root has no marker: %v", err)
	}
	if err := marker.Sync(); err != nil {
		t.Fatal(err)
	}
	// EXT4_IOC_SHUTDOWN, _IOR('X', 125, __u32), with EXT4_GOING_FLAGS_NOLOGFLUSH.
	const shutdown, withoutFlush = 0x8004587D, 2
	if err := unix.IoctlSetPointerInt(int(marker.Fd()), shutdown, withoutFlush); err != nil {
		t.Fatalf("stop the root's filesystem: %v", err)
	}
	_ = marker.Close()
	testkit.MustDocker(t, "rm", "-f", name)
	if err := unix.Unmount(root, 0); err != nil {
		t.Fatal(err)
	}
	command("mount", "-o", "loop", image, root)

	if _, err := os.Stat(filepath.Join(root, seededMarker)); err != nil {
		t.Fatalf("the committed marker is gone: %v", err)
	}
	want := testkit.MustDocker(t, "run", "--rm", busybox, "stat", "-c", "%s", "/bin/busybox")
	info, err := os.Stat(filepath.Join(root, "bin/busybox"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strconv.FormatInt(info.Size(), 10); got != want {
		t.Fatalf("the root marked seeded holds bin/busybox of %s bytes, want %s", got, want)
	}
}

func TestDatabaseStatusAndApplyRunAsThePlatformUidWithNoGroups(t *testing.T) {
	bin := dockerTest(t)
	link := testkit.ShortDir(t)
	if err := os.Chmod(link, 0o755); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, socket: filepath.Join(link, "agent.sock"), server: &linkServer{conns: make(chan *linkConn, 4), nodeCalls: make(chan *nodeCall)}}
	h.listen()
	t.Cleanup(h.grpc.Stop)
	name := runContainer(t, "-v", bin+":/opt/lazycloud/bin/supervisor:ro", "-v", link+":/run/lazycloud",
		"-e", SocketEnv+"=/run/lazycloud/agent.sock", "--entrypoint", "/opt/lazycloud/bin/supervisor", busybox)
	record := func(file string) []string {
		return []string{"sh", "-c", `echo "$(id -u) $(id -G)" > /tmp/` + file + `; echo role=primary`}
	}
	c := h.accept()
	c.configurePod(t, &hostproto.PodProcess{
		WorkingDirectory: "/",
		Command:          []string{"sh", "-c", `echo "$(id -u) $(id -G)" > /tmp/command; echo engine started; exec sleep 600`},
		DatabaseNode:     &hostproto.DatabaseNode{Status: record("status"), Apply: record("apply"), EngineUid: 4243, PlatformUid: 4242},
	}, "")
	h.nodeCall(t, "before it starts", anyReport).direct(&hostproto.DatabaseNodeDirective{Epoch: 1, Role: primary})
	for file, want := range map[string]string{"status": "4242 4242", "apply": "4242 4242"} {
		testkit.Eventually(t, file+" runs as "+want, func() bool {
			out, _ := testkit.Docker(t, "exec", name, "cat", "/tmp/"+file)
			return out == want
		})
	}
	if out, _ := testkit.Docker(t, "exec", name, "cat", "/tmp/command"); !strings.HasPrefix(out, "0 ") {
		t.Fatalf("the pod's command runs as %q, want root", out)
	}
}
