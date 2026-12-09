//go:build hostruntime

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func dockerExec(t *testing.T, id string, script string) (string, error) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "docker", "exec", dockerName(id), "sh", "-c", script).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// The capability mask of hostproto.DatabaseCapabilities: CHOWN, DAC_OVERRIDE,
// FOWNER, KILL, SETGID and SETUID.
const databaseCapabilityMask = "00000000000000eb"

func TestADatabaseContainersRootHoldsNoPrivilegeOverTheHostOrAnotherDatabase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	volumes := []testBlockVolume{e.blockVolume(t), e.blockVolume(t)}
	link := filepath.Join(volumes[1].byID, blockDevicePrefix+strings.Replace(volumes[0].id, "-", "", 1))
	if err := os.Symlink(volumes[0].device, link); err != nil {
		t.Fatal(err)
	}
	e.startAgent(func(cfg *Config) { cfg.blockDevices, cfg.DatabaseHost = volumes[1].byID, true })
	session := e.session()

	type database struct {
		id, secret string
		engine     uint32
		volume     testBlockVolume
	}
	start := func(d *database, epoch int64) {
		t.Helper()
		pod := databasePod("sh", "-c", `chown engine:engine /data/data && exec setpriv --reuid=engine --regid=engine --clear-groups sh -c '
umask 077; [ -s /data/data/secret ] || echo "$0" > /data/data/secret; exec sleep 600' `+d.secret)
		pod.GetDatabaseNode().EngineUid = d.engine
		pod.GetDatabaseNode().Status = []string{"sh", "-c", `head -n 1 > /tmp/status-stdin; tr '\0' '\n' < /proc/$$/environ > /tmp/status-environ; echo role=primary`}
		command := e.podCommand(pod)
		command.GetStart().BlockVolume = &hostproto.BlockVolumeMount{MountPath: "/data"}
		d.id = command.GetStart().GetContainerId()
		e.server.grantBlockVolume(d.id, blockGrant{
			grant:  &hostproto.AcquireBlockVolumeResponse{Ec2VolumeId: d.volume.id, Epoch: epoch, FormatAllowed: true},
			device: d.volume.device,
		})
		session.send(t, command)
		session.phase(t, d.id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
		session.await(t, "the engine writing its secret and status reading the node's", func() bool {
			out, err := dockerExec(t, d.id, "cat /data/data/secret /tmp/status-stdin")
			return err == nil && out == d.secret+"\n"+testEnginePassword
		})
	}
	databases := []*database{
		{secret: "first-" + strconv.Itoa(os.Getpid()), engine: 1<<20 + 1, volume: volumes[0]},
		{secret: "second-" + strconv.Itoa(os.Getpid()), engine: 1<<20 + 2, volume: volumes[1]},
	}
	for _, d := range databases {
		start(d, 1)
	}
	first, second := databases[0], databases[1]

	engineHostUID := func(d *database) string {
		t.Helper()
		top, err := e.docker.ContainerTop(t.Context(), dockerName(d.id), client.ContainerTopOptions{Arguments: []string{"-o", "pid,uid,args"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, process := range top.Processes {
			if strings.HasPrefix(process[2], "sleep 600") {
				return process[1]
			}
		}
		t.Fatalf("no engine process in %v", top.Processes)
		return ""
	}
	for _, d := range databases {
		if got, want := engineHostUID(d), strconv.Itoa(int(hostproto.DatabaseRemapRoot+d.engine)); got != want {
			t.Errorf("the engine of %s runs as host uid %s, want %s", d.id, got, want)
		}
	}
	for _, c := range []struct {
		name, script, want string
		fails              bool
	}{
		{name: "root maps to an unprivileged host uid", script: "cat /proc/self/uid_map",
			want: fmt.Sprintf("0 %d %d", hostproto.DatabaseRemapRoot, hostproto.DatabaseRemapIDs)},
		{name: "root's capabilities are the database's and no new ones", script: "grep -E '^(CapBnd|CapEff|CapPrm|NoNewPrivs)' /proc/self/status | tr -s '\\t' ' '",
			want: fmt.Sprintf("CapPrm: %[1]s\nCapEff: %[1]s\nCapBnd: %[1]s\nNoNewPrivs: 1", databaseCapabilityMask)},
		{name: "a capability cannot be raised", script: "setpriv --inh-caps +net_admin --ambient-caps +net_admin true", fails: true, want: "not permitted"},
		{name: "the root filesystem is read-only", script: "touch /usr/planted", fails: true, want: "Read-only file system"},
		{name: "/tmp is writable", script: "touch /tmp/written && echo ok", want: "ok"},
		{name: "the egress filter cannot be replaced", script: containerSupervisor + ` netfilter "{\"interfaces\": [\"$(cat /sys/class/net/eth0/address)\"], \"policy\": {\"block\": false}}"`, fails: true, want: "not permitted"},
		{name: "the host's volumes are out of reach", script: "ls " + filepath.Join(e.stateDir, "block-volumes", "mounts", second.id), fails: true, want: "No such file"},
	} {
		out, err := dockerExec(t, first.id, c.script)
		switch {
		case c.fails && (err == nil || !strings.Contains(out, c.want)):
			t.Errorf("%s: %q gave %q (%v), want a failure saying %q", c.name, c.script, out, err, c.want)
		case !c.fails && (err != nil || strings.Join(strings.Fields(out), " ") != strings.Join(strings.Fields(c.want), " ")):
			t.Errorf("%s: %q gave %q (%v), want %q", c.name, c.script, out, err, c.want)
		}
	}

	status, err := dockerExec(t, first.id, "cat /tmp/status-environ")
	if err != nil {
		t.Fatal(err)
	}
	environments := []string{status}
	top, err := e.docker.ContainerTop(t.Context(), dockerName(first.id), client.ContainerTopOptions{Arguments: []string{"-o", "pid"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, process := range top.Processes {
		environ, err := os.ReadFile("/proc/" + process[0] + "/environ")
		if err != nil {
			t.Fatal(err)
		}
		environments = append(environments, string(environ))
	}
	for _, environ := range environments {
		for _, secret := range []string{testEnginePassword, testReplicationPassword, testVerifier} {
			if strings.Contains(environ, secret) {
				t.Errorf("a database container's process holds a secret in its environment: %q", environ)
			}
		}
	}

	out, err := exec.CommandContext(t.Context(), "docker", "exec", "-u", strconv.Itoa(int(first.engine)), dockerName(second.id), "cat", "/data/data/secret").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Permission denied") {
		t.Errorf("one database's engine uid read another's volume: %s (%v)", out, err)
	}

	session.send(t, stopCommand(second.id, 0))
	session.phase(t, second.id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	moved := &database{secret: second.secret, engine: second.engine, volume: second.volume}
	start(moved, 2)
	if got, want := engineHostUID(moved), strconv.Itoa(int(hostproto.DatabaseRemapRoot+second.engine)); got != want {
		t.Errorf("the engine on the moved volume runs as host uid %s, want %s", got, want)
	}
}
