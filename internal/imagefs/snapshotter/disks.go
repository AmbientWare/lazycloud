package snapshotter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
)

const diskTraceWindow = time.Minute

type disks struct {
	cache   *frameCache
	dir     string
	http    *http.Client
	log     *slog.Logger
	inodes  atomic.Uint64
	mountMu sync.Mutex
	root    *gofs.Inode
	server  *fuse.Server

	grants grants[string, imagefs.Bucket]

	mu   sync.Mutex
	byID map[string]*disk
}

type disk struct {
	id       string
	grants   *grants[string, imagefs.Bucket]
	traceGen atomic.Uint32

	mu          sync.Mutex
	generations map[int64]*diskGeneration
	prefetches  map[int64]context.CancelFunc
	traceStart  time.Time
	trace       []uint32
	traced      map[uint32]bool
}

type diskGeneration struct {
	disk       *disk
	generation int64
	index      imagefs.DiskIndex
	name       string
	cache      *frameCache
	traced     []atomic.Uint32
}

func newDisks(dir string, cache *frameCache, client *http.Client, log *slog.Logger) *disks {
	return &disks{cache: cache, dir: dir, http: client, log: log, byID: map[string]*disk{}}
}

func (d *disks) mount() error {
	d.mountMu.Lock()
	defer d.mountMu.Unlock()
	if d.server != nil {
		return nil
	}
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return fmt.Errorf("create the disk directory: %w", err)
	}
	root := &gofs.Inode{}
	zero := time.Duration(0)
	server, err := gofs.Mount(d.dir, root, &gofs.Options{
		MountOptions: fuse.MountOptions{
			FsName: "disks",
			// Reads return bytes in memory; there is no file to splice.
			DisableSplice:    true,
			Name:             layersource.Snapshotter,
			Options:          []string{"ro", "default_permissions"},
			DirectMount:      true,
			DirectMountFlags: syscall.MS_RDONLY,
			MaxWrite:         maxRead,
			MaxReadAhead:     maxRead,
		},
		EntryTimeout:    &zero,
		AttrTimeout:     &zero,
		NegativeTimeout: &zero,
		NullPermissions: true,
	})
	if err != nil {
		return fmt.Errorf("mount the disk directory at %s: %w", d.dir, err)
	}
	d.root, d.server = root, server
	return nil
}

func (d *disks) lookup(id string) *disk {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.byID[id]
}

func (d *disks) grant(id string, g *imagefsproto.BucketGrant) error {
	creds, err := grantCredentials(g)
	if err != nil {
		return err
	}
	d.grants.put(id, creds.Expires, func() imagefs.Bucket { return grantBucket(d.http, g, creds) })
	return nil
}

func (k *disk) liveGrant() (imagefs.Bucket, error) {
	b, ok := k.grants.lookup(k.id)
	if !ok {
		return imagefs.Bucket{}, fmt.Errorf("disk %s: %w", k.id, errNoGrant)
	}
	return b, nil
}

func (d *disks) serve(ctx context.Context, req *imagefsproto.ServeDiskRequest) (*diskGeneration, error) { //nolint:contextcheck // a prefetch lives with the cache, not the call
	if _, ok := d.grants.lookup(req.GetDiskId()); !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "disk %s has no grant", req.GetDiskId())
	}
	d.mu.Lock()
	k := d.byID[req.GetDiskId()]
	if k == nil {
		k = &disk{id: req.GetDiskId(), grants: &d.grants, generations: map[int64]*diskGeneration{}, prefetches: map[int64]context.CancelFunc{}, traced: map[uint32]bool{}}
		d.byID[k.id] = k
	}
	d.mu.Unlock()
	k.mu.Lock()
	g := k.generations[req.GetGeneration()]
	k.mu.Unlock()
	if g == nil {
		var err error
		if g, err = d.open(ctx, k, req); err != nil {
			return nil, err
		}
	}
	if req.GetPrefetch() {
		k.mu.Lock()
		k.traceStart, k.trace = time.Now(), nil
		clear(k.traced)
		k.traceGen.Add(1)
		var life context.Context
		stop, running := k.prefetches[g.generation]
		if !running {
			life, stop = context.WithTimeout(d.cache.life, prefetchLife)
			k.prefetches[g.generation] = stop
		}
		k.mu.Unlock()
		if !running {
			d.cache.background.Go(func() {
				defer stop()
				d.prefetch(life, g)
			})
		}
	}
	if dir := req.GetFramesDir(); dir != "" {
		d.cache.take(dir, "disk:")
	}
	return g, nil
}

func (d *disks) open(ctx context.Context, k *disk, req *imagefsproto.ServeDiskRequest) (*diskGeneration, error) {
	if err := d.mount(); err != nil {
		return nil, err
	}
	raw, err := d.index(ctx, k, req)
	if err != nil {
		return nil, err
	}
	ix, err := imagefs.UnmarshalDisk(raw)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "index of disk %s generation %d: %v", k.id, req.GetGeneration(), err)
	}
	g := &diskGeneration{disk: k, generation: req.GetGeneration(), index: ix, cache: d.cache,
		name: k.id + "-" + strconv.FormatInt(req.GetGeneration(), 10), traced: make([]atomic.Uint32, len(ix.Frames))}
	k.mu.Lock()
	defer k.mu.Unlock()
	if served := k.generations[g.generation]; served != nil {
		return served, nil
	}
	k.generations[g.generation] = g
	d.cache.hold(g.keys(), 1)
	file := d.root.NewPersistentInode(ctx, &diskFile{gen: g}, gofs.StableAttr{Mode: syscall.S_IFREG, Ino: d.inodes.Add(1) + 1})
	d.root.AddChild(g.name, file, true)
	return g, nil
}

func (d *disks) index(ctx context.Context, k *disk, req *imagefsproto.ServeDiskRequest) ([]byte, error) {
	path := req.GetIndexPath()
	raw, err := os.ReadFile(path) //nolint:gosec // The disk engine's file; only root reaches the socket.
	fetched := errors.Is(err, fs.ErrNotExist)
	if fetched {
		key := imagefs.DiskIndexKey(k.id, req.GetGeneration(), req.GetIndexSha256())
		err = retry(ctx, func() error {
			grant, err := k.liveGrant()
			if err != nil {
				return err
			}
			raw, err = grant.Get(ctx, key, imagefs.MaxIndexSize)
			return err
		})
	}
	if errors.Is(err, errNoGrant) {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, fmt.Errorf("index of disk %s generation %d: %w", k.id, req.GetGeneration(), err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != req.GetIndexSha256() {
		return nil, status.Errorf(codes.InvalidArgument, "the index of disk %s generation %d does not match its sha256", k.id, req.GetGeneration())
	}
	if fetched {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o600); err != nil { //nolint:gosec // As the read above.
			return nil, fmt.Errorf("keep the index of disk %s: %w", k.id, err)
		}
		if err := os.Rename(tmp, path); err != nil {
			return nil, fmt.Errorf("keep the index of disk %s: %w", k.id, err)
		}
	}
	return raw, nil
}

func (d *disks) release(id string, keep int64) {
	k := d.lookup(id)
	if k == nil {
		d.grants.drop(id)
		return
	}
	k.mu.Lock()
	var gone []*diskGeneration
	for n, g := range k.generations {
		if n != keep {
			if stop := k.prefetches[n]; stop != nil {
				stop()
				delete(k.prefetches, n)
			}
			gone = append(gone, g)
			delete(k.generations, n)
		}
	}
	empty := len(k.generations) == 0
	k.mu.Unlock()
	for _, g := range gone {
		d.root.RmChild(g.name)
		if errno := d.root.NotifyEntry(g.name); errno != 0 && errno != syscall.ENOENT {
			d.log.Warn("dropping a disk file from the kernel's cache failed", "file", g.name, "error", errno)
		}
		d.cache.hold(g.keys(), -1)
	}
	if empty {
		d.mu.Lock()
		if d.byID[id] == k {
			delete(d.byID, id)
			d.grants.drop(id)
		}
		d.mu.Unlock()
	}
}

func (d *disks) prefetch(ctx context.Context, g *diskGeneration) {
	began := time.Now()
	order := slices.Concat(g.index.Start, g.index.Recent)
	seen := make(map[uint32]bool, len(order))
	order = slices.DeleteFunc(order, func(i uint32) bool {
		skip := seen[i] || g.index.Frames[i].Zero()
		seen[i] = true
		return skip
	})
	order = order[:min(len(order), d.cache.prefetchFrames())]
	fetched := d.cache.loadEach(ctx, g.frames(order))
	d.log.Info("disk prefetch ended", "disk_id", g.disk.id, "generation", g.generation, "frames", len(order),
		"fetched", fetched, "seconds", time.Since(began).Seconds(), "error", ctx.Err())
}

func (c *frameCache) prefetchFrames() int { return int(c.limit / imagefs.FrameSize / 4) }

func (d *disks) reads(id string) (*imagefsproto.DiskReadsResponse, error) {
	k := d.lookup(id)
	if k == nil {
		return nil, status.Errorf(codes.NotFound, "disk %s is not served", id)
	}
	k.mu.Lock()
	out := &imagefsproto.DiskReadsResponse{}
	if !k.traceStart.IsZero() && time.Since(k.traceStart) >= diskTraceWindow {
		out.StartFrames = slices.Clone(k.trace)
	}
	var newest *diskGeneration
	for _, g := range k.generations {
		if newest == nil || g.generation > newest.generation {
			newest = g
		}
	}
	k.mu.Unlock()
	if newest == nil {
		return out, nil
	}
	frames := map[frameKey]uint32{}
	for i, f := range slices.Backward(newest.index.Frames) {
		if !f.Zero() {
			frames[newest.key(i)] = uint32(i) //nolint:gosec // frames are below maxDiskFrames
		}
	}
	out.RecentFrames = d.cache.recentlyHeld(frames, d.cache.prefetchFrames())
	return out, nil
}

func (g *diskGeneration) record(frame int) {
	k := g.disk
	gen := k.traceGen.Load()
	if g.traced[frame].Load() == gen {
		return
	}
	n := uint32(frame) //nolint:gosec // frames are below maxDiskFrames
	k.mu.Lock()
	defer k.mu.Unlock()
	if time.Since(k.traceStart) < diskTraceWindow && !k.traced[n] && len(k.trace) < imagefs.MaxTraceReads {
		k.traced[n] = true
		k.trace = append(k.trace, n)
	}
	g.traced[frame].Store(gen)
}

func (g *diskGeneration) key(frame int) frameKey {
	return frameKey{object: "disk:" + hex.EncodeToString(g.index.Frames[frame].Digest[:])}
}

func (g *diskGeneration) frameLen(frame int) int { return g.index.FrameLen(frame) }

func (g *diskGeneration) keys() iter.Seq[frameKey] {
	return func(yield func(frameKey) bool) {
		for i, f := range g.index.Frames {
			if !f.Zero() && !yield(g.key(i)) {
				return
			}
		}
	}
}

func (g *diskGeneration) frames(list []uint32) iter.Seq2[frameSource, int] {
	return func(yield func(frameSource, int) bool) {
		for _, i := range list {
			if int(i) < len(g.index.Frames) && !g.index.Frames[i].Zero() && !yield(g, int(i)) {
				return
			}
		}
	}
}

func (g *diskGeneration) fetch(ctx context.Context, frame int) ([]byte, error) {
	f := g.index.Frames[frame]
	var data []byte
	err := retry(ctx, func() error {
		grant, err := g.disk.liveGrant()
		if err != nil {
			return err
		}
		packed, err := grant.Get(ctx, imagefs.DiskPrefix(g.disk.id)+f.Name(), f.Size)
		if err != nil {
			return err
		}
		data, err = g.cache.reader.DecodeDiskFrame(packed, f, g.index.FrameLen(frame))
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return nil, fmt.Errorf("read frame %d of disk %s generation %d: %w", frame, g.disk.id, g.generation, err)
	}
	return data, nil
}

type diskFile struct {
	gofs.Inode
	gen *diskGeneration
}

var (
	_ gofs.NodeGetattrer = (*diskFile)(nil)
	_ gofs.NodeOpener    = (*diskFile)(nil)
	_ gofs.NodeReader    = (*diskFile)(nil)
	_ gofs.NodeLseeker   = (*diskFile)(nil)
)

func (f *diskFile) Getattr(_ context.Context, _ gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFREG | 0o400
	out.Nlink = 1
	out.Size = uint64(f.gen.index.Size) //nolint:gosec // sizes are validated positive
	out.Blksize = hostproto.DiskBlockBytes
	return 0
}

type untraced struct{}

func (f *diskFile) Open(_ context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	if flags&layersource.UntracedOpen != 0 {
		return untraced{}, fuse.FOPEN_DIRECT_IO, 0
	}
	return nil, fuse.FOPEN_DIRECT_IO, 0
}

// Read fills dest from off, frame by frame; a frame of zeros reads as
// zeros. A read the store cannot serve fails whole with EIO, logged.
func (f *diskFile) Read(ctx context.Context, fh gofs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	g := f.gen
	_, quiet := fh.(untraced)
	dest = dest[:max(0, min(int64(len(dest)), g.index.Size-off))]
	for done := 0; done < len(dest); {
		pos := off + int64(done)
		frame, within := int(pos/imagefs.FrameSize), pos%imagefs.FrameSize
		part := dest[done:min(len(dest), done+int(imagefs.FrameSize-within))]
		if g.index.Frames[frame].Zero() {
			clear(part)
			done += len(part)
			continue
		}
		if !quiet {
			g.record(frame)
		}
		if _, _, err := g.cache.read(g, frame, part, within); err != nil { //nolint:contextcheck // a shared fetch runs under the cache's life
			g.cache.log.ErrorContext(ctx, "disk read failed", "disk_id", g.disk.id, "generation", g.generation, "offset", pos, "error", err)
			return nil, syscall.EIO
		}
		done += len(part)
	}
	return fuse.ReadResultData(dest), 0
}

// Lseek reports frames of zeros as holes.
func (f *diskFile) Lseek(_ context.Context, _ gofs.FileHandle, off uint64, whence uint32) (uint64, syscall.Errno) {
	ix := f.gen.index
	if off >= uint64(ix.Size) { //nolint:gosec // sizes are validated positive
		return 0, syscall.ENXIO
	}
	data := whence == unix.SEEK_DATA
	if !data && whence != unix.SEEK_HOLE {
		return 0, syscall.EINVAL
	}
	for i := int(off / imagefs.FrameSize); i < len(ix.Frames); i++ { //nolint:gosec // off is below the size checked above.
		if ix.Frames[i].Zero() != data {
			return max(off, uint64(i)*imagefs.FrameSize), 0 //nolint:gosec // frame offsets are positive
		}
	}
	if data {
		return 0, syscall.ENXIO
	}
	return uint64(ix.Size), 0 //nolint:gosec // sizes are validated positive
}

func (d *disks) path(g *diskGeneration) string { return filepath.Join(d.dir, g.name) }

type diskSources struct {
	imagefsproto.UnimplementedDiskSourcesServer
	disks *disks
}

func (s diskSources) GrantDisk(_ context.Context, req *imagefsproto.GrantDiskRequest) (*imagefsproto.GrantDiskResponse, error) {
	if !imagefs.DiskID(req.GetDiskId()) {
		return nil, status.Error(codes.InvalidArgument, "disk_id is not a disk id")
	}
	return &imagefsproto.GrantDiskResponse{}, s.disks.grant(req.GetDiskId(), req.GetGrant())
}

func (s diskSources) ServeDisk(ctx context.Context, req *imagefsproto.ServeDiskRequest) (*imagefsproto.ServeDiskResponse, error) {
	if !imagefs.DiskID(req.GetDiskId()) || req.GetGeneration() <= 0 || !filepath.IsAbs(req.GetIndexPath()) {
		return nil, status.Error(codes.InvalidArgument, "a served generation needs a disk id, a number and an absolute index path")
	}
	g, err := s.disks.serve(ctx, req)
	if err != nil {
		return nil, err
	}
	return &imagefsproto.ServeDiskResponse{Path: s.disks.path(g)}, nil
}

func (s diskSources) ReleaseDisk(_ context.Context, req *imagefsproto.ReleaseDiskRequest) (*imagefsproto.ReleaseDiskResponse, error) {
	s.disks.release(req.GetDiskId(), req.GetKeep())
	return &imagefsproto.ReleaseDiskResponse{}, nil
}

func (s diskSources) DiskReads(_ context.Context, req *imagefsproto.DiskReadsRequest) (*imagefsproto.DiskReadsResponse, error) {
	return s.disks.reads(req.GetDiskId())
}
