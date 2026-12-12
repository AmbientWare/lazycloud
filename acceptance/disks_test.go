//go:build hostruntime

package acceptance

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/diskengine"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// A devbox's root disk outlives its agent and its host: written on a host
// whose agent then updates to this tree's release, the running devbox still
// reads the bytes, and stopped and started on another host whose engine
// holds nothing of the disk, it reads them again. It needs root and the nbd
// module, as hosts run the disk engine. It runs before the parallel tests:
// an agent that starts recovers every disk under the host's disk root that
// it does not run, as the one agent of a host does after a restart.
func TestDevboxDiskSurvivesAnAgentUpdateAndMovesBetweenHosts(t *testing.T) {
	if err := diskengine.Check(); err != nil {
		t.Skip(err)
	}
	old := oldRelease(t)
	dist := t.TempDir()
	head := offerHead(t, dist)
	p := startServer(t, serverOptions{dist: dist})
	ctx := t.Context()
	p.startHostAgent(p.installRelease(old))
	p.awaitHost()
	start, stop := p.deployDevbox()
	start()

	first, firstHost := p.readyDevbox(uuid.Nil)
	written := p.shell(first, "head -c 33554432 /dev/urandom > /root/moved && sha256sum /root/moved")
	p.publish(head)
	testkit.Eventually(t, "the host to run "+head.version, func() bool { return p.agentVersion() == head.version })
	if running, _ := p.readyDevbox(uuid.Nil); running != first {
		t.Fatalf("the update replaced the devbox's container %s with %s", first, running)
	}
	if read := p.shell(first, "sha256sum /root/moved"); read != written {
		t.Fatalf("after the update the disk holds %s, written %s", read, written)
	}
	stop()

	var err error
	if p.join, _, err = p.compute.CreateJoinToken(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	p.startHostAgent(p.installRelease(head))
	testkit.Eventually(t, "the second host to join", func() bool {
		var online int
		if err := p.pool.QueryRow(ctx, "select count(*) from hosts where state = 'online'").Scan(&online); err != nil {
			t.Fatal(err)
		}
		return online == 2
	})
	if _, err := p.pool.Exec(ctx, "update hosts set capacity_state = 'cordoned' where id = $1", firstHost); err != nil {
		t.Fatal(err)
	}
	start()
	second, _ := p.readyDevbox(firstHost)
	if read := p.shell(second, "sha256sum /root/moved"); read != written {
		t.Fatalf("the moved disk holds %s, written %s", read, written)
	}
	stop()
}

// A machine that stops serving a devbox's disk loses the writes that had not
// reached the disk. A devbox running then stops and says why. One that had
// stopped has nothing left to say it, so the disk does, in both cases, until
// its next start, which reads what had reached the disk. Either says it in
// plain words, naming nothing of the machine.
func TestADiskThatStoppedBeingServedSaysSoAndKeepsWhatReachedIt(t *testing.T) {
	if err := diskengine.Check(); err != nil {
		t.Skip(err)
	}
	p := startPlatform(t)
	start, stop := p.deployDevbox()
	const why = "stopped being served"
	container := func(id uuid.UUID) apitypes.Container {
		t.Helper()
		var c apitypes.Container
		if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/containers/"+id.String(), nil, &c); status != http.StatusOK {
			t.Fatalf("read the devbox's container: %d", status)
		}
		return c
	}
	disk := func() apitypes.Disk {
		t.Helper()
		var page apitypes.DiskPage
		if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/disks", nil, &page); status != http.StatusOK || len(page.Disks) != 1 {
			t.Fatalf("list the workspace's disks: %d %+v", status, page.Disks)
		}
		return page.Disks[0]
	}
	plain := func(what, message string) {
		t.Helper()
		for _, host := range []string{"/", "qemu", "nbd", disk().Id.String()} {
			if strings.Contains(message, host) {
				t.Fatalf("%s names the machine's %q: %s", what, host, message)
			}
		}
	}
	signalDaemon := func(signal string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "pkill", "-"+signal, "-f", "qemu-storage-daemon.*"+disk().Id.String()).CombinedOutput()
		if err != nil {
			t.Fatalf("signal the disk's daemon: %v: %s", err, out)
		}
	}
	// restarted starts the devbox on its released disk, which must say why it
	// stopped being served until then and hold what had reached it.
	restarted := func(written string) uuid.UUID {
		t.Helper()
		testkit.Eventually(t, "the disk to be released saying it stopped being served", func() bool {
			d := disk()
			return d.Status == apitypes.Detached && d.Failure != nil && d.Failure.Operation == apitypes.DiskOperationRelease &&
				strings.Contains(d.Failure.Message, why)
		})
		plain("the disk's failure", disk().Failure.Message)
		start()
		running, _ := p.readyDevbox(uuid.Nil)
		if read := p.shell(running, "sha256sum /root/moved"); read != written {
			t.Fatalf("the disk that stopped being served holds %s, written %s", read, written)
		}
		if failure := disk().Failure; failure != nil {
			t.Fatalf("the disk started again still says %+v", failure)
		}
		return running
	}
	// write writes a file in the devbox and has the host write its filesystems
	// out, as a publish does the disk's, so the file has reached the disk.
	write := func(running uuid.UUID) string {
		t.Helper()
		written := p.shell(running, "head -c 1048576 /dev/urandom > /root/moved && sha256sum /root/moved")
		if out, err := exec.CommandContext(t.Context(), "sync").CombinedOutput(); err != nil {
			t.Fatalf("write the host's filesystems out: %v: %s", err, out)
		}
		return written
	}

	start()
	running, _ := p.readyDevbox(uuid.Nil)
	written := write(running)
	signalDaemon("KILL")
	testkit.Eventually(t, "the running devbox to stop and say its disk stopped being served", func() bool {
		c := container(running)
		return c.State == apitypes.ContainerStateStopped && c.ExitMessage != nil && strings.Contains(*c.ExitMessage, why)
	})
	plain("the devbox's exit", *container(running).ExitMessage)
	running = restarted(written)

	// The daemon answers nothing while the stopped devbox's disk is saved,
	// then dies.
	written = write(running)
	signalDaemon("STOP")
	if status := p.apiCall(http.MethodPost, "/v1/workspaces/ws/apps/dev/workloads/pod/box/devbox/stop", nil, nil); status != http.StatusOK {
		t.Fatalf("stop the devbox: %d", status)
	}
	testkit.Eventually(t, "the devbox to stop", func() bool { return container(running).State == apitypes.ContainerStateStopped })
	if c := container(running); c.ExitMessage != nil && strings.Contains(*c.ExitMessage, why) {
		t.Fatalf("the devbox stopped saying %q before its disk stopped being served", *c.ExitMessage)
	}
	signalDaemon("KILL")
	restarted(written)
	stop()
}

// deployDevbox deploys a devbox on the disk box for an owner who is not
// billed. start starts it; stop stops it and waits for its disk's release.
func (p *platform) deployDevbox() (start, stop func()) {
	t := p.t
	t.Helper()
	ctx := t.Context()
	var owner uuid.UUID
	if err := p.pool.QueryRow(ctx, "select id from users limit 1").Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := billing.NewBilling(p.pool, billing.Config{}, p.logger).SetComplimentary(ctx, owner, true); err != nil {
		t.Fatal(err)
	}
	box := spec("box", "", p.upload(map[string]string{"app.py": ""}), nil)
	box.Kind, box.Handler = apitypes.WorkloadKindPod, nil
	box.Pod = &apitypes.PodSpec{Kind: apitypes.PodKindDevbox}
	box.Disks = &[]apitypes.DiskMountSpec{{Name: "box", SizeBytes: 10 << 30, MountPath: "/"}}
	p.deploy("dev", box)
	start = func() {
		t.Helper()
		if status := p.apiCall(http.MethodPost, "/v1/workspaces/ws/apps/dev/workloads/pod/box/devbox/start", nil, nil); status != http.StatusOK {
			t.Fatalf("start the devbox: %d", status)
		}
	}
	stop = func() {
		t.Helper()
		if status := p.apiCall(http.MethodPost, "/v1/workspaces/ws/apps/dev/workloads/pod/box/devbox/stop", nil, nil); status != http.StatusOK {
			t.Fatalf("stop the devbox: %d", status)
		}
		testkit.Eventually(t, "the stopped devbox to save and release its disk", func() bool {
			var released bool
			if err := p.pool.QueryRow(t.Context(), "select released_at is not null from disks where name = 'box'").Scan(&released); err != nil {
				t.Fatal(err)
			}
			return released
		})
	}
	return start, stop
}

func (p *platform) readyDevbox(not uuid.UUID) (uuid.UUID, uuid.UUID) {
	p.t.Helper()
	defer func() {
		if !p.t.Failed() {
			return
		}
		var state string
		_ = p.pool.QueryRow(p.t.Context(), `
select coalesce(json_agg(json_build_object('state', c.state, 'stop', c.stop_reason, 'error', c.exit_message, 'wait', c.capacity_wait, 'host', c.host_id))::text, '[]')
       || (select json_agg(json_build_object('host', h.id, 'slots', h.disk_slots))::text from hosts h)
from containers c join releases r on r.id = c.release_id join workloads w on w.id = r.workload_id where w.name = 'box'`).Scan(&state)
		p.t.Logf("the devbox's containers and the hosts: %s", state)
	}()
	type placed struct{ container, host uuid.UUID }
	box := testkit.Await(p.t, "the devbox to be ready", func() (placed, bool) {
		var box placed
		err := p.pool.QueryRow(p.t.Context(), `
select c.id, c.host_id from containers c join releases r on r.id = c.release_id join workloads w on w.id = r.workload_id
where w.name = 'box' and c.state = 'ready' and c.host_id <> $1`, not).Scan(&box.container, &box.host)
		return box, err == nil
	})
	return box.container, box.host
}

var sha256Line = regexp.MustCompile(`\b([0-9a-f]{64})\s+/root/moved`)

func (p *platform) shell(container uuid.UUID, command string) string {
	p.t.Helper()
	ctx := p.t.Context()
	url := strings.Replace(p.api, "http", "ws", 1) + "/v1/workspaces/ws/containers/" + container.String() + "/shell"
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + p.token}}})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		p.t.Fatalf("open a shell: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(1 << 20)
	if err := conn.Write(ctx, websocket.MessageBinary, []byte(command+"; exit\n")); err != nil {
		p.t.Fatal(err)
	}
	var out strings.Builder
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			p.t.Fatalf("the shell ended without exiting: %v; it printed %q", err, out.String())
		}
		if kind == websocket.MessageBinary {
			out.Write(data)
			continue
		}
		var msg struct {
			Type    string `json:"type"`
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			p.t.Fatal(err)
		}
		if msg.Type == "error" || msg.Type == "exit" && msg.Code != 0 {
			p.t.Fatalf("the shell failed: %+v; it printed %q", msg, out.String())
		}
		if msg.Type == "exit" {
			break
		}
	}
	m := sha256Line.FindStringSubmatch(out.String())
	if m == nil {
		p.t.Fatalf("the shell printed no checksum: %q", out.String())
	}
	return m[1]
}
