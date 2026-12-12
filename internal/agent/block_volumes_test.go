//go:build hostruntime

package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const testBlockVolumeBytes = 64 << 20

func hostTool(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

type testBlockVolume struct {
	id, device, byID string
}

func (e *env) blockVolume(t *testing.T) testBlockVolume {
	t.Helper()
	dir := t.TempDir()
	image := filepath.Join(dir, "volume.img")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, testBlockVolumeBytes); err != nil {
		t.Fatal(err)
	}
	v := testBlockVolume{
		id:     "vol-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:17],
		device: hostTool(t, "losetup", "--find", "--show", image),
		byID:   filepath.Join(dir, "by-id"),
	}
	mounts := filepath.Join(e.stateDir, "block-volumes", "mounts")
	t.Cleanup(func() {
		entries, _ := os.ReadDir(mounts)
		for _, entry := range entries {
			_ = unix.Unmount(filepath.Join(mounts, entry.Name()), unix.MNT_DETACH)
		}
		hostTool(t, "losetup", "--detach", v.device)
	})
	if err := os.Mkdir(v.byID, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v.device, filepath.Join(v.byID, blockDevicePrefix+strings.Replace(v.id, "-", "", 1))); err != nil {
		t.Fatal(err)
	}
	return v
}

func (v testBlockVolume) signature(t *testing.T) string {
	t.Helper()
	signature, err := blockSignature(t.Context(), v.device)
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

func (v testBlockVolume) writeFile(t *testing.T, name, content string) {
	t.Helper()
	dir := t.TempDir()
	hostTool(t, "mount", v.device, dir)
	err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	hostTool(t, "umount", dir)
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) blockReleases() []blockRelease {
	view := e.server.view
	view.mu.Lock()
	defer view.mu.Unlock()
	return slices.Clone(view.blockReleases)
}

func TestBlockVolumeIsFormattedOnlyWhenEmptyAndAllowed(t *testing.T) {
	t.Parallel()
	const kept = "written before this container"
	cases := []struct {
		name          string
		prepare       func(*testing.T, testBlockVolume)
		formatAllowed bool
		starts        bool
		signature     string
	}{
		{name: "empty and allowed is formatted", formatAllowed: true, starts: true, signature: blockFilesystem},
		{name: "empty and not allowed fails untouched", formatAllowed: false, starts: false, signature: ""},
		{
			name: "a filesystem is kept though formatting is allowed", formatAllowed: true, starts: true, signature: blockFilesystem,
			prepare: func(t *testing.T, v testBlockVolume) {
				hostTool(t, "mkfs.ext4", "-q", v.device)
				v.writeFile(t, "kept", kept)
			},
		},
		{
			name: "another signature fails untouched though formatting is allowed", formatAllowed: true, starts: false, signature: "swap",
			prepare: func(t *testing.T, v testBlockVolume) { hostTool(t, "mkswap", v.device) },
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			volume := e.blockVolume(t)
			if c.prepare != nil {
				c.prepare(t, volume)
			}
			e.startAgent(func(cfg *Config) {
				cfg.blockDevices, cfg.DatabaseHost, cfg.OCIRuntime = volume.byID, true, runtimeRunsc
			})
			session := e.session()
			if !session.hello.GetDatabaseHost() {
				t.Fatal("a database host's Hello does not state its role")
			}
			start := e.podCommand(databasePod("sleep", "300"))
			start.GetStart().BlockVolume = &hostproto.BlockVolumeMount{MountPath: "/data"}
			id := start.GetStart().GetContainerId()
			e.server.grantBlockVolume(id, blockGrant{
				grant:  &hostproto.AcquireBlockVolumeResponse{Ec2VolumeId: volume.id, Epoch: 7, FormatAllowed: c.formatAllowed},
				device: volume.device,
			})
			session.send(t, start)

			view := e.server.view
			if c.starts {
				session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
				view.mu.Lock()
				mounted := slices.Clone(view.blockMounted)
				view.mu.Unlock()
				if len(mounted) != 1 || mounted[0].GetContainerId() != id || mounted[0].GetEpoch() != 7 {
					t.Fatalf("mounted reports %v, want one for the container at epoch 7", mounted)
				}
				mountpoint := filepath.Join(e.stateDir, "block-volumes", "mounts", id)
				if c.prepare != nil {
					got, err := os.ReadFile(filepath.Join(mountpoint, "kept"))
					if err != nil || string(got) != kept {
						t.Fatalf("the file written before the start reads %q: %v", got, err)
					}
				}
				for _, dir := range []string{mountpoint, filepath.Join(mountpoint, blockDataDir)} {
					var stat unix.Stat_t
					if err := unix.Stat(dir, &stat); err != nil || stat.Uid != hostproto.DatabaseRemapRoot || stat.Gid != hostproto.DatabaseRemapRoot {
						t.Fatalf("an attached volume's %s is owned by %d:%d (%v), want container root's %d", dir, stat.Uid, stat.Gid, err, hostproto.DatabaseRemapRoot)
					}
				}
				inspect, err := e.docker.ContainerInspect(t.Context(), dockerName(id), client.ContainerInspectOptions{})
				if err != nil || inspect.Container.HostConfig.Runtime != runtimeRunc {
					t.Fatalf("a database host's container runs under %q, want %s: %v", inspect.Container.HostConfig.Runtime, runtimeRunc, err)
				}
				session.send(t, stopCommand(id, 0))
			}
			exit := session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit()
			if !c.starts && (exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED ||
				exit.GetMessage() != "the machine could not attach the container's volume") {
				t.Fatalf("exit %v, want a failed start that names nothing of the machine", exit)
			}
			if released := e.blockReleases(); len(released) != 1 || released[0].mounted {
				t.Fatalf("the exit was reported with releases %v, want the volume unmounted and released first", released)
			}
			if got := volume.signature(t); got != c.signature {
				t.Fatalf("the device holds %q after the container, want %q", got, c.signature)
			}
			if !c.starts {
				view.mu.Lock()
				mounted := len(view.blockMounted)
				view.mu.Unlock()
				if mounted != 0 {
					t.Fatalf("a refused volume was reported mounted %d times", mounted)
				}
			}
		})
	}
}

func TestBlockVolumeIsReleasedOnlyOnceUnmounted(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		hold func(t *testing.T, volume testBlockVolume, container, mountpoint string) (free func())
	}{
		{name: "a file on it is open", hold: func(t *testing.T, _ testBlockVolume, _, mountpoint string) func() {
			inUse, err := os.Create(filepath.Join(mountpoint, "in-use"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inUse.Close() })
			return func() {
				if err := inUse.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "the device is mounted elsewhere", hold: func(t *testing.T, volume testBlockVolume, _, _ string) func() {
			elsewhere := t.TempDir()
			hostTool(t, "mount", volume.device, elsewhere)
			t.Cleanup(func() { _ = unix.Unmount(elsewhere, unix.MNT_DETACH) })
			return func() { hostTool(t, "umount", elsewhere) }
		}},
		{name: "its container still runs", hold: func(t *testing.T, _ testBlockVolume, container, _ string) func() {
			other := newEnv(t)
			other.startAgent()
			session := other.session()
			start := other.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "300"}})
			start.GetStart().ContainerId = container
			session.send(t, start)
			session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
			return func() {
				session.send(t, stopCommand(container, 0))
				session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			volume := e.blockVolume(t)
			hostTool(t, "mkfs.ext4", "-q", volume.device)
			container := uuid.NewString()
			e.server.grantBlockVolume(container, blockGrant{device: volume.device})
			lease := filepath.Join(e.stateDir, "block-volumes", "leases", container+".json")
			mountpoint := filepath.Join(e.stateDir, "block-volumes", "mounts", container)
			for _, dir := range []string{filepath.Dir(lease), mountpoint} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			record, err := json.Marshal(heldBlockVolume{VolumeID: volume.id, Epoch: 3})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lease, record, 0o600); err != nil {
				t.Fatal(err)
			}
			hostTool(t, "mount", volume.device, mountpoint)
			free := c.hold(t, volume, container, mountpoint)

			configure := func(cfg *Config) { cfg.blockDevices = volume.byID }
			first := e.startAgent(configure)
			e.server.view.await(t, "the agent finding the volume in use", func() bool {
				return e.logged("releasing a block volume failed", container) != ""
			})
			first.stop()
			if released := e.blockReleases(); len(released) != 0 {
				t.Fatalf("a volume in use was released: %v", released)
			}
			if _, err := os.Stat(lease); err != nil {
				t.Fatalf("a refused release dropped its lease record: %v", err)
			}
			free()

			e.startAgent(configure)
			e.server.view.await(t, "the release of the block volume", func() bool { return len(e.server.view.blockReleases) > 0 })
			released := e.blockReleases()
			if len(released) != 1 || released[0].request.GetContainerId() != container || released[0].request.GetEpoch() != 3 {
				t.Fatalf("releases %v, want one for the container at epoch 3", released)
			}
			if released[0].mounted {
				t.Fatal("the volume was released while its filesystem was still mounted")
			}
		})
	}
}

func TestAnExitedContainerWhoseBlockVolumeCannotBeReleasedStopsReportingReady(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	volume := e.blockVolume(t)
	e.startAgent(func(cfg *Config) {
		cfg.blockDevices, cfg.DatabaseHost, cfg.OCIRuntime = volume.byID, true, runtimeRunsc
	})
	session := e.session()
	start := e.podCommand(databasePod("sleep", "300"))
	start.GetStart().BlockVolume = &hostproto.BlockVolumeMount{MountPath: "/data"}
	id := start.GetStart().GetContainerId()
	e.server.grantBlockVolume(id, blockGrant{
		grant:  &hostproto.AcquireBlockVolumeResponse{Ec2VolumeId: volume.id, Epoch: 7, FormatAllowed: true},
		device: volume.device,
	})
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	inUse, err := os.Create(filepath.Join(e.stateDir, "block-volumes", "mounts", id, "in-use"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inUse.Close() })

	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_UNHEALTHY)
	if released := e.blockReleases(); len(released) != 0 {
		t.Fatalf("a volume in use was released: %v", released)
	}
}

func TestAStoppedContainerReleasesItsBlockVolumeUnmountedBeforeItsExitIsReported(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	volume := e.blockVolume(t)
	e.startAgent(func(cfg *Config) {
		cfg.blockDevices, cfg.DatabaseHost, cfg.OCIRuntime = volume.byID, true, runtimeRunsc
	})
	session := e.session()
	start := e.podCommand(databasePod("sh", "-c", "echo kept > /data/data/marker && sync && sleep 300"))
	start.GetStart().BlockVolume = &hostproto.BlockVolumeMount{MountPath: "/data"}
	id := start.GetStart().GetContainerId()
	e.server.grantBlockVolume(id, blockGrant{
		grant:  &hostproto.AcquireBlockVolumeResponse{Ec2VolumeId: volume.id, Epoch: 5, FormatAllowed: true},
		device: volume.device,
	})
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	marker := filepath.Join(e.stateDir, "block-volumes", "mounts", id, blockDataDir, "marker")
	session.await(t, "the container writing its marker", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
	e.server.view.await(t, "a node report that measures the volume", func() bool {
		return slices.ContainsFunc(e.server.view.nodeReports, func(r *hostproto.DatabaseNodeReport) bool {
			return r.GetContainerId() == id && r.GetVolumeUsedBytes() > 0 && r.GetVolumeUsedBytes() < r.GetVolumeTotalBytes()
		})
	})

	session.send(t, stopCommand(id, 0))
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	released := e.blockReleases()
	switch {
	case len(released) != 1 || released[0].request.GetEpoch() != 5:
		t.Fatalf("releases %v, want one at epoch 5", released)
	case released[0].mounted:
		t.Fatal("the volume was released while its filesystem was still mounted")
	case released[0].exitReported:
		t.Fatal("the container's exit was reported before its volume was released")
	}
	dir := t.TempDir()
	hostTool(t, "mount", "-o", "ro", volume.device, dir)
	data, err := os.ReadFile(filepath.Join(dir, blockDataDir, "marker"))
	hostTool(t, "umount", dir)
	if err != nil || strings.TrimSpace(string(data)) != "kept" {
		t.Fatalf("the released volume holds %q, %v; want the container's marker", data, err)
	}
}

func TestABlockVolumeWhoseLeaseCannotBeReadIsReleasedAtTheEpochTheServerGranted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	volume := e.blockVolume(t)
	hostTool(t, "mkfs.ext4", "-q", volume.device)
	container := uuid.NewString()
	e.server.grantBlockVolume(container, blockGrant{
		grant:  &hostproto.AcquireBlockVolumeResponse{Ec2VolumeId: volume.id, Epoch: 3},
		device: volume.device,
	})
	lease := filepath.Join(e.stateDir, "block-volumes", "leases", container+".json")
	mountpoint := filepath.Join(e.stateDir, "block-volumes", "mounts", container)
	for _, dir := range []string{filepath.Dir(lease), mountpoint} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(lease, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostTool(t, "mount", volume.device, mountpoint)

	e.startAgent(func(cfg *Config) { cfg.blockDevices = volume.byID })
	e.server.view.await(t, "the release of the block volume", func() bool { return len(e.server.view.blockReleases) > 0 })
	released := e.blockReleases()
	if len(released) != 1 || released[0].request.GetContainerId() != container || released[0].request.GetEpoch() != 3 || released[0].mounted {
		t.Fatalf("releases %v, want one for the container at epoch 3 with the volume unmounted", released)
	}
}
