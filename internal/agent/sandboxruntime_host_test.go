//go:build hostruntime

package agent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestASandboxKeepsNoMountTheHostUnmountsWhileItRuns(t *testing.T) {
	t.Parallel()
	if imagefstest.OCIRuntime() != runtimeRunsc {
		t.Skip("needs LAZYCLOUD_TEST_OCI_RUNTIME=runsc")
	}
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	// A filesystem on a loop device, as a disk's is on its own device: the
	// kernel frees the device once nothing holds the filesystem.
	dir := t.TempDir()
	image, mountpoint := filepath.Join(dir, "disk.img"), filepath.Join(dir, "mnt")
	if err := os.Mkdir(mountpoint, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{
		{"truncate", "-s", "64M", image},
		{"mkfs.ext4", "-q", "-F", image},
		{"mount", "-o", "loop", image, mountpoint},
	} {
		if out, err := exec.CommandContext(t.Context(), command[0], command[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", command, err, out)
		}
	}
	t.Cleanup(func() { _ = unix.Unmount(mountpoint, unix.MNT_DETACH) })
	out, err := exec.CommandContext(t.Context(), "findmnt", "-n", "-o", "SOURCE", mountpoint).Output()
	if err != nil {
		t.Fatal(err)
	}
	backing := filepath.Join("/sys/block", filepath.Base(strings.TrimSpace(string(out))), "loop", "backing_file")
	if _, err := os.Stat(backing); err != nil {
		t.Fatalf("the mounted filesystem's device: %v", err)
	}

	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	if err := unix.Unmount(mountpoint, 0); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the device of the filesystem the host unmounted is free while the sandbox runs", func() bool {
		_, err := os.Stat(backing)
		return errors.Is(err, os.ErrNotExist)
	})
	if running := testkit.MustDocker(t, "inspect", "-f", "{{.State.Running}}", "lazycloud-"+id); strings.TrimSpace(running) != "true" {
		t.Fatalf("the sandbox no longer runs: %s", running)
	}
}
