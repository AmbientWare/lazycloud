package snapshotter

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/errdefs"
	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
)

const (
	maxRead     = 1 << 20
	attrTimeout = 24 * time.Hour
)

var errClosed = errors.New("snapshotter is closed")

type mountedLayer struct {
	layer  *layer
	dir    string
	server *fuse.Server
}

type mounts struct {
	root      string
	ms        *storage.MetaStore
	cache     *frameCache
	log       *slog.Logger
	teardowns *sync.WaitGroup
	mounted   map[string]*mountedLayer
	holds     map[string]int
	dirty     bool
}

func (s *snapshotter) run(ctx context.Context, m *mounts) {
	defer close(s.done)
	for {
		select {
		case fn := <-s.requests:
			fn(m)
		case <-ctx.Done():
			return
		}
	}
}

func (s *snapshotter) do(ctx context.Context, fn func(m *mounts) error) error {
	reply := make(chan error, 1)
	select {
	case s.requests <- func(m *mounts) { reply <- fn(m) }:
		return <-reply
	case <-s.done:
		return errClosed
	case <-ctx.Done():
		return fmt.Errorf("wait for mounts: %w", ctx.Err())
	}
}

func (s *snapshotter) hold(ctx context.Context, refs []lazyRef) (func(), error) {
	if len(refs) == 0 {
		return func() {}, nil
	}
	detached := context.WithoutCancel(ctx)
	err := s.do(ctx, func(m *mounts) error {
		for i, r := range refs {
			if _, ok := m.mounted[r.id]; !ok {
				m.dirty = true
			}
			if err := m.mount(r); err != nil { //nolint:contextcheck // a layer's mount and fill outlive the call
				m.unhold(refs[:i])
				m.tidy(detached)
				return err
			}
			m.holds[r.id]++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return func() {
		_ = s.do(detached, func(m *mounts) error {
			m.unhold(refs)
			m.tidy(detached)
			return nil
		})
	}, nil
}

func (m *mounts) unhold(refs []lazyRef) {
	for _, r := range refs {
		if m.holds[r.id]--; m.holds[r.id] <= 0 {
			delete(m.holds, r.id)
		}
	}
}

func (m *mounts) tidy(ctx context.Context) {
	if m.dirty {
		m.reconcile(ctx)
	}
}

func (s *snapshotter) reconcileNow(ctx context.Context) error {
	return s.do(ctx, func(m *mounts) error {
		m.reconcile(ctx)
		return nil
	})
}

func (m *mounts) reconcile(ctx context.Context) {
	needed, err := m.needed(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "listing the layers snapshots need failed", "error", err)
		return
	}
	m.dirty = false
	for _, r := range needed {
		if err := m.mount(r); err != nil { //nolint:contextcheck // a layer's background fetch lives with its mount, not the call
			m.log.ErrorContext(ctx, "mounting a layer failed", "snapshot", r.id, "layer", r.digest, "error", err)
		}
	}
	for id := range m.mounted {
		if _, ok := needed[id]; ok {
			continue
		}
		if m.holds[id] > 0 {
			m.dirty = true
			continue
		}
		if err := m.unmount(id); err != nil {
			m.dirty = true
			m.log.WarnContext(ctx, "unmounting an unused layer failed", "snapshot", id, "error", err)
		}
	}
}

func (s *snapshotter) removeLazy(ctx context.Context, id string, remove func() error) error {
	return s.do(ctx, func(m *mounts) error {
		if m.holds[id] > 0 {
			return fmt.Errorf("layer snapshot %s is being mounted: %w", id, errdefs.ErrFailedPrecondition)
		}
		if _, ok := m.mounted[id]; ok {
			if err := m.unmount(id); err != nil {
				return fmt.Errorf("layer snapshot %s is in use: %w: %w", id, errdefs.ErrFailedPrecondition, err)
			}
		}
		if err := remove(); err != nil {
			m.reconcile(ctx)
			return err
		}
		return nil
	})
}

func (m *mounts) mount(r lazyRef) error {
	if _, ok := m.mounted[r.id]; ok {
		return nil
	}
	dir := filepath.Join(m.root, "snapshots", r.id)
	raw, err := os.ReadFile(filepath.Join(dir, indexFile))
	if err != nil {
		return fmt.Errorf("read index of layer %s: %w", r.digest, err)
	}
	ix, err := imagefs.Unmarshal(raw)
	if err != nil {
		return fmt.Errorf("index of layer %s: %w", r.digest, err)
	}
	if ix.Layer != r.digest {
		return fmt.Errorf("%w: snapshot %s holds layer %s, labelled %s", imagefs.ErrInvalidIndex, r.id, ix.Layer, r.digest)
	}
	if span, traced := m.cache.starts.start(r.digest, "snapshotter.mount"); traced {
		defer span.End()
	}
	l := m.cache.mount(ix)
	root := newRoot(l)
	timeout := attrTimeout
	fsDir := filepath.Join(dir, "fs")
	server, err := gofs.Mount(fsDir, root, &gofs.Options{
		MountOptions: fuse.MountOptions{
			AllowOther: true,
			FsName:     string(r.digest),
			Name:       layersource.Snapshotter,
			Options:    []string{"ro", "default_permissions"},
			// Read-only, keeping setuid files and device nodes as a
			// local layer does.
			DirectMountStrict: true,
			DirectMountFlags:  syscall.MS_RDONLY,
			MaxWrite:          maxRead,
			MaxReadAhead:      maxRead,
		},
		EntryTimeout:    &timeout,
		AttrTimeout:     &timeout,
		NegativeTimeout: &timeout,
		NullPermissions: true,
		RootStableAttr:  &gofs.StableAttr{Ino: 1},
		OnAdd:           root.build,
	})
	if err != nil {
		m.cache.unmount(l)
		return fmt.Errorf("mount layer %s: %w", r.digest, err)
	}
	m.mounted[r.id] = &mountedLayer{layer: l, dir: fsDir, server: server}
	return nil
}

func (m *mounts) unmount(id string) error {
	ml := m.mounted[id]
	if err := unix.Unmount(ml.dir, 0); err != nil {
		return fmt.Errorf("unmount layer %s: %w", ml.layer.digest, err)
	}
	delete(m.mounted, id)
	m.cache.unmount(ml.layer)
	m.teardowns.Go(ml.server.Wait)
	return nil
}

func (m *mounts) needed(ctx context.Context) (map[string]lazyRef, error) {
	ids := make(map[string]string)
	infos := make(map[string]snapshots.Info)
	err := m.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		names, err := storage.IDMap(ctx)
		if err != nil {
			return err
		}
		for id, name := range names {
			ids[name] = id
		}
		return storage.WalkInfo(ctx, func(_ context.Context, info snapshots.Info) error {
			infos[info.Name] = info
			return nil
		})
	})
	// A store that never held a snapshot has no bucket yet.
	if err != nil && !errdefs.IsNotFound(err) {
		return nil, fmt.Errorf("read snapshots: %w", err)
	}
	needed := make(map[string]lazyRef)
	seen := make(map[string]bool)
	for name, info := range infos {
		if _, lazy := lazyRefOf(ids[name], info); lazy {
			continue
		}
		for name := info.Parent; name != "" && !seen[name]; name = infos[name].Parent {
			seen[name] = true
			if ref, lazy := lazyRefOf(ids[name], infos[name]); lazy {
				needed[ref.id] = ref
			}
		}
	}
	return needed, nil
}

// The FUSE connections of mounts a previous process left died with it, so
// containers and disks still using them get I/O errors.
//
// This process never starts another, as containerd's unmount does: a child
// closes its copies of the files open on these mounts and waits for this
// process to answer, which it cannot while Go waits for the child.
func clearStale(root string) error {
	root, err := filepath.EvalSymlinks(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find stale mounts: %w", err)
	}
	layers, disks := filepath.Join(root, "snapshots")+"/", filepath.Join(root, disksDir)
	stale, err := mountinfo.GetMounts(func(m *mountinfo.Info) (skip, stop bool) {
		return !strings.HasPrefix(m.Mountpoint, layers) && m.Mountpoint != disks, false
	})
	if err != nil {
		return fmt.Errorf("find stale mounts: %w", err)
	}
	for _, m := range slices.Backward(stale) {
		if err := unix.Unmount(m.Mountpoint, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("detach stale mount %s: %w", m.Mountpoint, err)
		}
	}
	return nil
}
