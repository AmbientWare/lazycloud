package diskengine

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// Seal makes everything written to an attached disk so far part of a sealed
// layer, which Publish then uploads. It flushes the filesystem and freezes
// it only when the head took writes. An attachment whose daemon, device,
// mount or served base is gone, whose filesystem stops after a write
// failed, before the seal or during it, or whose daemon answers nothing for
// the silence limit and is killed, is released and its head sealed with
// the writes that reached it; Seal then returns
// ErrAttachmentLost, saying what went, and the disk is detached. A detached
// disk whose head may hold unsealed writes is sealed without a daemon.
// Sealing a disk with nothing new succeeds without change.
func (e *Engine) Seal(ctx context.Context, diskID string) error {
	return e.withDisk(ctx, diskID, requireState, func(p diskPaths, state *diskState) error {
		if state.Attachment == nil {
			if state.Head == headEmpty {
				return nil
			}
			return sealOrphanedHead(ctx, p, state)
		}
		lost := attachmentLost(p, state)
		if lost == nil {
			err := telemetry.Step(ctx, "diskengine.seal", func(ctx context.Context) error { return e.seal(ctx, p, state) })
			if err == nil {
				return nil
			}
			if lost = attachmentLost(p, state); lost == nil {
				if lost = filesystemLost(err); lost == nil {
					return err
				}
			}
		}
		mountpoint := state.Attachment.Mountpoint
		if err := e.releaseAttachment(ctx, p, state, lost); err != nil {
			return fmt.Errorf("release disk %s, whose attachment was lost (%s): %w", p.id, lost.Error(), err)
		}
		return fmt.Errorf("disk %s at %s: %w", p.id, mountpoint, lost)
	})
}

func attachmentLost(p diskPaths, state *diskState) *lostError {
	a := state.Attachment
	if err := baseLost(a); err != nil {
		return &lostError{lostBase, err}
	}
	healthy, err := attachmentHealthy(p, state)
	switch {
	case err != nil:
		return &lostError{lostChecked, err}
	case healthy:
		return filesystemReadOnly(a)
	}
	if daemonMayRun(p, a.DaemonPID) {
		return &lostError{lostDevice, fmt.Errorf("its NBD device %s or mount at %s went", a.Device, a.Mountpoint)}
	}
	if why, err := os.ReadFile(p.silencedFile()); err == nil {
		return &lostError{lostSilent, errors.New(string(why))}
	}
	return &lostError{lostDaemon, fmt.Errorf("qemu-storage-daemon %d stopped", a.DaemonPID)}
}

// Status reports the bytes of the frames the disk's layers write that no
// committed generation holds, as publish stores them whole, which the
// disk's dirty budget bounds, whether Stall stalls its writes, and an
// ErrAttachmentLost saying what went when an attachment stopped working. It
// takes no lock and changes nothing.
func (e *Engine) Status(ctx context.Context, diskID string) (dirty int64, stalled bool, err error) {
	p, err := e.paths(diskID)
	if err != nil {
		return 0, false, err
	}
	state, err := requireState(p)
	if err != nil {
		return 0, false, err
	}
	if state.Attachment != nil && state.Attachment.Mounted {
		if err := attachmentLost(p, state); err != nil {
			return 0, false, err
		}
	}
	_, frames, err := dirtyFrames(ctx, p, state.Layers)
	if err != nil {
		return 0, false, err
	}
	return int64(len(frames)) * imagefs.FrameSize, state.Stalled, nil
}

// Stall freezes, or with stall false thaws, the filesystem of an attached
// disk, so its writers wait while it holds all the unpublished writes its
// budget allows. Seal and Publish work on a stalled disk; Detach thaws it.
func (e *Engine) Stall(ctx context.Context, diskID string, stall bool) error {
	return e.withDisk(ctx, diskID, requireState, func(p diskPaths, state *diskState) error {
		if state.Stalled == stall || state.Attachment == nil || !state.Attachment.Mounted {
			return nil
		}
		state.Stalled = stall
		if err := saveState(p, state); err != nil {
			return err
		}
		d := e.served(p, state.Attachment)
		if stall {
			return d.freeze(ctx)
		}
		return d.thawIfFrozen(ctx)
	})
}

func (e *Engine) seal(ctx context.Context, p diskPaths, state *diskState) error {
	d := e.served(p, state.Attachment)
	return d.monitor(ctx, state, func(client *qmpClient) error {
		if state.Stalled {
			return sealFrozen(ctx, p, state, client)
		}
		if err := d.sync(ctx); err != nil {
			return err
		}
		written, err := headWritten(ctx, client, state.head().node())
		if err != nil {
			return err
		}
		if !written && state.Head == headEmpty {
			return nil
		}
		if err := d.freeze(ctx); err != nil {
			return err
		}
		return errors.Join(sealFrozen(ctx, p, state, client), d.thaw(ctx))
	})
}

func sealFrozen(ctx context.Context, p diskPaths, state *diskState, client *qmpClient) error {
	head := state.head()
	written, err := headWritten(ctx, client, head.node())
	if err != nil {
		return err
	}
	if !written && state.Head == headEmpty {
		return nil
	}
	next := state.newLayer()
	path := p.layerPath(next)
	if err := createLayer(ctx, path, state.SizeBytes); err != nil {
		return err
	}
	state.Layers = append(state.Layers, next)
	previous := state.Head
	state.Head = headEmpty
	if err := saveState(p, state); err != nil {
		return errors.Join(err, removeIfExists(path))
	}
	rollback := func(cause error) error {
		state.Layers = state.Layers[:len(state.Layers)-1]
		state.Head = previous
		return errors.Join(cause, saveState(p, state), removeIfExists(path))
	}
	// A caller that leaves once the daemon has a command would roll back a
	// layer the daemon may already export; the daemon's answer, or the kill
	// of a silent daemon, ends the wait instead.
	ctx = context.WithoutCancel(ctx)
	if err := client.execute(ctx, "blockdev-add", layerBlockdev(p, next, nil, true), nil); err != nil {
		return rollback(err)
	}
	err = client.execute(ctx, "transaction", map[string]any{
		"actions": []any{map[string]any{
			"type": "blockdev-snapshot",
			"data": map[string]any{"node": head.node(), "overlay": next.node()},
		}},
	}, nil)
	if err != nil {
		delErr := client.execute(ctx, "blockdev-del", map[string]any{"node-name": next.node()}, nil)
		return rollback(errors.Join(err, delErr))
	}
	return nil
}

// Detach unmounts the disk, disconnects its device, stops its daemon and
// has the snapshotter stop serving its generations and forget its grant,
// even for a disk whose attach failed before anything was kept. The local
// stack stays for the next attach, holding any writes no Publish sealed,
// so a release publishes before detaching. Detaching a detached disk
// succeeds.
func (e *Engine) Detach(ctx context.Context, diskID string) error {
	return e.withDisk(ctx, diskID, loadState, func(p diskPaths, state *diskState) error {
		if state != nil {
			if err := e.teardown(ctx, p, state, nil); err != nil {
				return err
			}
		}
		if _, err := e.bases.ReleaseDisk(ctx, &imagefsproto.ReleaseDiskRequest{DiskId: p.id}); err != nil {
			return fmt.Errorf("release the served generations: %w", err)
		}
		return nil
	})
}

// Recover releases whatever an attachment from a previous agent still holds,
// unmounting, disconnecting and stopping its daemon, and seals a head that
// may hold writes nobody sealed so the next Publish uploads them. The writes
// are crash-consistent: whatever had reached the file. Call it for every
// disk List reports attached at a mount of the agent whose container no
// longer runs when the agent starts. A disk with no local state, or detached with a head known to be
// empty, needs nothing.
func (e *Engine) Recover(ctx context.Context, diskID string) error {
	return e.withDisk(ctx, diskID, loadState, func(p diskPaths, state *diskState) error {
		if state == nil || (state.Attachment == nil && state.Head == headEmpty) {
			return nil
		}
		if state.Attachment != nil {
			if err := e.releaseAttachment(ctx, p, state, nil); err != nil {
				return err
			}
		} else if err := sealOrphanedHead(ctx, p, state); err != nil {
			return err
		}
		e.log.InfoContext(ctx, "disk recovered", "disk_id", p.id, "sealed_layers", len(state.sealed()))
		return nil
	})
}

func (e *Engine) releaseAttachment(ctx context.Context, p diskPaths, state *diskState, lost *lostError) error {
	state.Head = headMayHoldWrites
	if err := e.teardown(ctx, p, state, lost); err != nil {
		return err
	}
	return sealOrphanedHead(ctx, p, state)
}

func sealOrphanedHead(ctx context.Context, p diskPaths, state *diskState) error {
	held, err := layerHoldsData(ctx, p, state.head())
	if err != nil {
		return err
	}
	if held {
		next := state.newLayer()
		if err := createLayer(ctx, p.layerPath(next), state.SizeBytes); err != nil {
			return err
		}
		state.Layers = append(state.Layers, next)
	}
	state.Head = headEmpty
	return saveState(p, state)
}

func layerHoldsData(ctx context.Context, p diskPaths, l layer) (bool, error) {
	extents, err := mapLayers(ctx, p, []layer{l})
	if err != nil {
		return false, err
	}
	return len(extents) > 0, nil
}

// Evict deletes a detached disk's local copy. Writes no committed generation
// holds are lost; List reports which disks have them. It waits for the
// disk's other operations.
func (e *Engine) Evict(diskID string) error {
	return e.withDisk(context.Background(), diskID, loadState, func(p diskPaths, state *diskState) error {
		if state != nil && state.Attachment != nil {
			return fmt.Errorf("%w: disk %s is attached at %s; detach it first", ErrInvalid, p.id, state.Attachment.Mountpoint)
		}
		if err := os.RemoveAll(p.dir()); err != nil {
			return fmt.Errorf("evict disk %s: %w", p.id, err)
		}
		e.log.Info("disk evicted", "disk_id", p.id)
		return nil
	})
}

// List describes every disk kept under the root, for recovering them at
// startup and choosing what to evict. A directory without state is an
// attach that never finished and holds nothing unpublished.
func (e *Engine) List(ctx context.Context) ([]LocalDisk, error) {
	entries, err := os.ReadDir(e.root)
	if errors.Is(err, os.ErrNotExist) {
		return []LocalDisk{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", e.root, err)
	}
	disks := []LocalDisk{}
	for _, entry := range entries {
		if !entry.IsDir() || !imagefs.DiskID(entry.Name()) {
			continue
		}
		state, err := loadState(diskPaths{root: e.root, id: entry.Name()})
		if err != nil {
			return nil, fmt.Errorf("describe disk %s: %w", entry.Name(), err)
		}
		disk := LocalDisk{DiskID: entry.Name()}
		if state != nil {
			disk.Lost = state.Lost
			if state.Attachment != nil {
				disk.Mountpoint = state.Attachment.Mountpoint
			}
		}
		disks = append(disks, disk)
	}
	return disks, nil
}
