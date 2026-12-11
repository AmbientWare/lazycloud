package agent

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// isolateSandboxRuntime gives the directory of the sandbox runtime's binary
// a mount of its own. A sandbox's processes start in a user namespace with
// a copy of every mount the host holds and leave the copy for a root of
// their own, but the kernel keeps the whole copy for as long as a process
// runs a binary from its root filesystem. A disk detached meanwhile then
// stays mounted there, and its device taken, until the sandbox exits. A
// binary on a mount of its own keeps only that mount.
func isolateSandboxRuntime(ctx context.Context, docker *client.Client, runtime string) error {
	if runtime != runtimeRunsc {
		return nil
	}
	info, err := docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return fmt.Errorf("docker info: %w", err)
	}
	configured, ok := info.Info.Runtimes[runtime]
	if !ok {
		return fmt.Errorf("no Docker runtime is named %s", runtime)
	}
	binary, err := exec.LookPath(configured.Path)
	if err != nil {
		return fmt.Errorf("find the runtime's binary: %w", err)
	}
	if binary, err = filepath.EvalSymlinks(binary); err != nil {
		return fmt.Errorf("find the runtime's binary: %w", err)
	}
	dir := filepath.Dir(binary)
	// Agents that start together mount the directory once: each holds its
	// lock while it looks and mounts.
	held, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = unix.Close(held) }()
	if err := unix.Flock(held, unix.LOCK_EX); err != nil {
		return fmt.Errorf("lock %s: %w", dir, err)
	}
	mounts, err := hostproto.ReadMounts()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(mounts, func(m hostproto.Mount) bool { return m.Path == dir }) {
		return nil
	}
	if err := unix.Mount(dir, dir, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("mount %s on itself: %w", dir, err)
	}
	return nil
}
