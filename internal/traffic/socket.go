package traffic

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// ListenInLinkDir listens on the socket name in dir, a container's link
// directory, and lets the container connect: any of its users, or for a
// database the container's root alone. It replaces a socket of that name in
// one step, so a container always finds one, and a connection to the old one
// stays with whoever listens there. Closing the listener leaves the name.
func ListenInLinkDir(ctx context.Context, dir, name string, database bool) (net.Listener, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open link directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	fresh := strings.TrimSuffix(name, ".sock") + ".new"
	if err := root.RemoveAll(fresh); err != nil {
		return nil, fmt.Errorf("remove a stale link socket: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", filepath.Join(dir, fresh))
	if err != nil {
		return nil, fmt.Errorf("listen on link socket: %w", err)
	}
	if unix, ok := listener.(*net.UnixListener); ok {
		unix.SetUnlinkOnClose(false)
	}
	if err := place(root, fresh, name, database); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	return listener, nil
}

func place(root *os.Root, fresh, name string, database bool) error {
	mode := hostproto.AnyUserSocketMode
	if database {
		mode = 0o600
		if err := root.Lchown(fresh, int(hostproto.DatabaseRemapRoot), int(hostproto.DatabaseRemapRoot)); err != nil {
			return fmt.Errorf("chown link socket: %w", err)
		}
	}
	if err := root.Chmod(fresh, mode); err != nil {
		return fmt.Errorf("chmod link socket: %w", err)
	}
	// The container writes here too, and a directory does not give way to a
	// rename.
	if held, err := root.Lstat(name); err == nil && held.IsDir() {
		if err := root.RemoveAll(name); err != nil {
			return fmt.Errorf("remove a directory at the link socket: %w", err)
		}
	}
	if err := root.Rename(fresh, name); err != nil {
		return fmt.Errorf("place link socket: %w", err)
	}
	return nil
}
