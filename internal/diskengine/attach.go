package diskengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"go.opentelemetry.io/otel/attribute"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// Attach has the snapshotter serve the disk's base generation, prefetching
// the frames the disk read at its last start and before its last stop,
// starts its daemon over the local stack, connects an NBD device and mounts
// it. Nothing is downloaded first. The local stack is kept when it is on the
// same base, with any writes the last holder here left in it, and is
// otherwise replaced by an empty head. Attaching a disk already healthy at
// the same mountpoint and size succeeds without change. A disk grows to
// SizeBytes but never shrinks. The host must pass Check.
func (e *Engine) Attach(ctx context.Context, req AttachRequest) error {
	if req.SizeBytes <= 0 || req.SizeBytes%hostproto.DiskBlockBytes != 0 {
		return fmt.Errorf("%w: size must be a positive multiple of %d, got %d", ErrInvalid, hostproto.DiskBlockBytes, req.SizeBytes)
	}
	if !filepath.IsAbs(req.Mountpoint) {
		return fmt.Errorf("%w: mountpoint must be absolute, got %q", ErrInvalid, req.Mountpoint)
	}
	if b := req.Base; b != nil && (b.Generation <= 0 || !hostproto.IsSHA256(b.IndexSHA256)) {
		return fmt.Errorf("%w: generation %d needs a positive number and a sha256 index digest", ErrInvalid, b.Generation)
	}
	target := filepath.Clean(req.Mountpoint)
	return e.withDisk(ctx, req.DiskID, loadState, func(p diskPaths, state *diskState) error {
		if state != nil && state.Attachment != nil {
			if attachmentLost(p, state) == nil {
				if state.Attachment.Mountpoint != target {
					return fmt.Errorf("%w: disk %s is already attached at %s", ErrInvalid, p.id, state.Attachment.Mountpoint)
				}
				if state.SizeBytes != req.SizeBytes {
					return fmt.Errorf("%w: disk %s is attached at %d bytes; detach it before attaching at %d",
						ErrInvalid, p.id, state.SizeBytes, req.SizeBytes)
				}
				return nil
			}
			if err := e.teardown(ctx, p, state); err != nil {
				return fmt.Errorf("release the previous attachment: %w", err)
			}
		}
		if err := stopUnrecordedDaemon(ctx, p); err != nil {
			return err
		}

		state, err := e.start(ctx, p, state, req, target)
		if err != nil {
			return err
		}
		formats := state.Unformatted
		err = telemetry.Step(ctx, "diskengine.connect_and_mount", func(ctx context.Context) error { return connectAndMount(ctx, p, state) },
			attribute.Bool("lazycloud.format", formats))
		if err != nil {
			return errors.Join(err, e.teardown(context.WithoutCancel(ctx), p, state))
		}
		e.log.InfoContext(ctx, "disk attached", "disk_id", p.id, "generation", generationOf(state.Base),
			"formatted", formats, "device", state.Attachment.Device)
		return nil
	})
}

func (e *Engine) start(ctx context.Context, p diskPaths, state *diskState, req AttachRequest, target string) (*diskState, error) {
	if err := commitRecordedUpload(p, state, req.Base); err != nil {
		return nil, err
	}
	reuse, err := reusable(p, state, req.Base)
	if err != nil {
		return nil, err
	}
	if !reuse {
		if err := discardFencedCopy(p); err != nil {
			return nil, err
		}
	}
	basePath, baseSize := "", int64(0)
	if req.Base != nil {
		err := telemetry.Step(ctx, "diskengine.serve_base", func(ctx context.Context) error {
			served, err := e.bases.ServeDisk(ctx, &imagefsproto.ServeDiskRequest{
				DiskId: p.id, Generation: req.Base.Generation, IndexSha256: req.Base.IndexSHA256, IndexPath: p.baseIndex(), Prefetch: true,
			})
			if err != nil {
				return fmt.Errorf("serve the base generation: %w", err)
			}
			info, err := os.Stat(served.GetPath())
			if err != nil {
				return fmt.Errorf("stat the base generation: %w", err)
			}
			basePath, baseSize = served.GetPath(), info.Size()
			return nil
		}, attribute.Int64("lazycloud.generation", req.Base.Generation))
		if err != nil {
			return nil, err
		}
	}
	if reuse {
		err = growKept(ctx, p, state, req.SizeBytes)
	} else {
		state, err = newStack(ctx, p, req, baseSize)
	}
	if err != nil {
		return nil, err
	}
	return state, telemetry.Step(ctx, "diskengine.start_daemon", func(ctx context.Context) error { return startAttachment(ctx, p, state, target, basePath) })
}

func commitRecordedUpload(p diskPaths, state *diskState, base *Generation) error {
	if state == nil || state.Pending == nil || base == nil || state.Pending.generation() != *base {
		return nil
	}
	held, err := state.commitPending(p)
	if err != nil {
		return err
	}
	if err := saveState(p, state); err != nil {
		return err
	}
	for _, l := range held {
		if err := removeIfExists(p.layerPath(l)); err != nil {
			return err
		}
	}
	return nil
}

func discardFencedCopy(p diskPaths) error {
	if err := os.RemoveAll(p.dir()); err != nil {
		return fmt.Errorf("remove stale local copy: %w", err)
	}
	if err := os.MkdirAll(p.layerDir(), 0o700); err != nil {
		return fmt.Errorf("create layer directory: %w", err)
	}
	return nil
}

func growKept(ctx context.Context, p diskPaths, state *diskState, size int64) error {
	if state.SizeBytes > size {
		return fmt.Errorf("%w: disk %s is %d bytes and cannot shrink to %d", ErrInvalid, p.id, state.SizeBytes, size)
	}
	if state.SizeBytes < size {
		return growHead(ctx, p, state, size)
	}
	return nil
}

func newStack(ctx context.Context, p diskPaths, req AttachRequest, baseSize int64) (*diskState, error) {
	if baseSize > req.SizeBytes {
		return nil, fmt.Errorf("%w: generation %d of disk %s is %d bytes and cannot shrink to %d", ErrInvalid, generationOf(req.Base), p.id, baseSize, req.SizeBytes)
	}
	state := &diskState{DiskID: p.id, SizeBytes: req.SizeBytes, Base: req.Base, Head: headEmpty,
		Unformatted: req.Base == nil, GrowFilesystem: req.Base != nil && baseSize < req.SizeBytes}
	head := state.newLayer()
	if err := createLayer(ctx, p.layerPath(head), req.SizeBytes); err != nil {
		return nil, err
	}
	state.Layers = []layer{head}
	return state, saveState(p, state)
}

func generationOf(g *Generation) int64 {
	if g == nil {
		return 0
	}
	return g.Generation
}

func reusable(p diskPaths, state *diskState, base *Generation) (bool, error) {
	if state == nil || (state.Base == nil) != (base == nil) || state.Base != nil && *state.Base != *base {
		return false, nil
	}
	for _, l := range state.Layers {
		present, err := pathExists(p.layerPath(l))
		if err != nil || !present {
			return false, err
		}
	}
	return true, nil
}

func startAttachment(ctx context.Context, p diskPaths, state *diskState, mountpoint, basePath string) error {
	a := &attachment{Mountpoint: mountpoint}
	if basePath != "" {
		var err error
		a.BasePath = basePath
		if a.BaseMount, err = servingMount(basePath); err != nil {
			return err
		}
	}
	pid, err := startDaemon(ctx, p, state, basePath)
	if err != nil {
		return err
	}
	a.DaemonPID = pid
	state.Attachment = a
	if err := saveState(p, state); err != nil {
		return errors.Join(err, stopDaemon(context.WithoutCancel(ctx), p, pid))
	}
	return nil
}

func connectAndMount(ctx context.Context, p diskPaths, state *diskState) error {
	device, err := connectNBD(ctx, p, state.SizeBytes, func(device string) error {
		state.Attachment.Device = device
		return saveState(p, state)
	})
	if err != nil {
		return err
	}
	if state.Unformatted {
		if err := formatExt4(ctx, device); err != nil {
			return err
		}
		state.Unformatted = false
		if err := saveState(p, state); err != nil {
			return err
		}
	}
	if err := mountExt4(device, state.Attachment.Mountpoint); err != nil {
		return err
	}
	state.Attachment.Mounted = true
	if err := saveState(p, state); err != nil {
		return err
	}
	if !state.GrowFilesystem {
		return nil
	}
	if err := growExt4(ctx, device); err != nil {
		return err
	}
	state.GrowFilesystem = false
	return saveState(p, state)
}

func growHead(ctx context.Context, p diskPaths, state *diskState, size int64) error {
	if _, err := runTool(ctx, toolImage, "resize", "-q", "-f", "qcow2", p.layerPath(state.head()), strconv.FormatInt(size, 10)); err != nil {
		return err
	}
	state.SizeBytes = size
	state.GrowFilesystem = true
	return saveState(p, state)
}

func attachmentHealthy(p diskPaths, state *diskState) (bool, error) {
	a := state.Attachment
	if !a.Mounted || a.Device == "" || !daemonAlive(p, a.DaemonPID) || !nbdConnected(a.Device) {
		return false, nil
	}
	points, err := mountsOf(a.Device)
	if err != nil {
		return false, err
	}
	return slices.Contains(points, a.Mountpoint), nil
}

func baseLost(a *attachment) error {
	if a.BasePath == "" {
		return nil
	}
	mount, err := servingMount(a.BasePath)
	if err != nil {
		return fmt.Errorf("the snapshotter stopped serving the disk's base: %w", err)
	}
	if mount != a.BaseMount {
		return errors.New("the snapshotter serving the disk's base restarted")
	}
	return nil
}

func (e *Engine) teardown(ctx context.Context, p diskPaths, state *diskState) error {
	a := state.Attachment
	if a == nil {
		return nil
	}
	if a.Device != "" {
		// The kernel fails a request the daemon died holding only when the
		// device is disconnected, and a sync or an unmount of the disk
		// waits on that request until then.
		if !daemonAlive(p, a.DaemonPID) {
			if err := disconnectNBD(ctx, a.Device); err != nil {
				return err
			}
		}
		points, err := mountsOf(a.Device)
		if err != nil {
			return err
		}
		if slices.Contains(points, a.Mountpoint) {
			if err := thawIfFrozen(a.Mountpoint); err != nil {
				return err
			}
			// Unmounting flushes a filesystem only when it removes its last
			// mount, which a copy kept in another mount namespace is not, so
			// the flush is asked for here. While the attachment works, one
			// that fails leaves the disk attached for the caller to try
			// again. A lost attachment has nothing left to write to.
			lost := attachmentLost(p, state)
			if err := syncFilesystem(a.Mountpoint); err != nil {
				if lost == nil {
					return fmt.Errorf("the disk's last writes did not reach it: %w", err)
				}
				e.log.WarnContext(ctx, "a lost disk attachment's last writes did not reach the disk", "disk_id", p.id, "cause", lost, "error", err)
			}
			if err := unmount(a.Mountpoint); err != nil {
				return err
			}
			if points, err = mountsOf(a.Device); err != nil {
				return err
			}
		}
		if len(points) > 0 {
			return fmt.Errorf("device busy: %s is still mounted at %v", a.Device, points)
		}
		if err := disconnectNBD(ctx, a.Device); err != nil {
			return err
		}
	}
	if daemonAlive(p, a.DaemonPID) {
		if err := recordHeadWrites(ctx, p, state); err != nil {
			return err
		}
		if err := stopDaemon(ctx, p, a.DaemonPID); err != nil {
			return err
		}
	} else {
		state.Head = headMayHoldWrites
	}
	state.Attachment, state.Stalled = nil, false
	return saveState(p, state)
}
