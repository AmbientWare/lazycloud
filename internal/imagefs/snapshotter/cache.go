package snapshotter

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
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
	"time"

	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/singleflight"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
)

const (
	fetchAttempts = 3
	fetchTimeout  = 2 * time.Minute
	trimEvery     = 5 * time.Second
	frameDecoders = 16
	writeQueue    = 16
	// keptFrames bounds the volume frames held in memory for reads that come
	// back: GeeseFS reads a range again once its own buffers drop it.
	keptFrames = 32
)

var errNoGrant = errors.New("no live grant")

type frameKey struct {
	object string
	frame  int
}

type frameSource interface {
	key(frame int) frameKey
	frameLen(frame int) int
	fetch(ctx context.Context, frame int) ([]byte, error)
}

type cachedFrame struct {
	key  frameKey
	path string
	size int64
	held bool
	used time.Time
}

type liveLayer struct {
	layer    *layer
	mounts   int
	stopFill context.CancelFunc
}

type unstored struct {
	src         objectSource
	data        []byte
	cacheLocked struct {
		queued bool
	}
}

// The store is frameCache's durable source: the cache starts empty and
// refills on reads.
type frameCache struct {
	dir        string
	limit      int64
	reserve    int64
	fillBytes  int64
	http       *http.Client
	log        *slog.Logger
	grants     grants[imagefs.Digest, layerURLs]
	traces     *tracer
	starts     *startTraces
	fetches    singleflight.Group
	slots      chan struct{}
	reader     *imagefs.FrameReader
	taken      atomic.Uint64
	filling    chan struct{}
	pmu        sync.Mutex
	prefetches map[string]*context.CancelFunc
	background sync.WaitGroup
	life       context.Context
	writes     chan frameKey
	writer     sync.WaitGroup

	mu         sync.Mutex
	used       int64
	free       int64
	idle, held list.List
	frames     map[frameKey]*list.Element
	holds      map[frameKey]int
	live       map[imagefs.Digest]*liveLayer
	mountWake  chan struct{}
	unstored   map[frameKey]*unstored
	kept       []frameKey
	objects    map[string]*storedObject
	objectList list.List
	links      map[string]*storedObject
	linkDir    string
	linkMu     sync.Mutex
}

func newFrameCache(life context.Context, dir string, cfg Config) (*frameCache, error) {
	if err := os.RemoveAll(dir); err != nil {
		return nil, fmt.Errorf("clear frame cache: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create frame cache: %w", err)
	}
	reader, err := imagefs.NewFrameReader(frameDecoders)
	if err != nil {
		return nil, err //nolint:wrapcheck // the decoder names itself
	}
	c := &frameCache{
		dir: dir, limit: cfg.CacheBytes, reserve: cfg.ReserveBytes, fillBytes: cfg.FillBytes, http: cfg.HTTP, log: cfg.Logger, reader: reader,
		traces:     &tracer{traces: make(map[string]*trace)},
		starts:     &startTraces{tracer: cfg.Tracer, byName: map[string]*startTrace{}, byLayer: map[imagefs.Digest]*startTrace{}},
		slots:      make(chan struct{}, cfg.Fetches),
		filling:    make(chan struct{}, max(1, cfg.Fetches/2)),
		prefetches: make(map[string]*context.CancelFunc),
		life:       life,
		frames:     make(map[frameKey]*list.Element),
		holds:      make(map[frameKey]int),
		live:       make(map[imagefs.Digest]*liveLayer),
		mountWake:  make(chan struct{}),
		writes:     make(chan frameKey, writeQueue),
		unstored:   make(map[frameKey]*unstored),
		objects:    make(map[string]*storedObject),
		links:      make(map[string]*storedObject),
		linkDir:    cfg.LinkDir,
	}
	if cfg.LinkDir != "" {
		if err := clearLinks(cfg.LinkDir); err != nil {
			return nil, err
		}
	}
	c.free = c.freeBytes()
	c.writer.Go(c.write)
	return c, nil
}

func (c *frameCache) newLayer(ix imagefs.Index) *layer {
	return &layer{
		digest: ix.Layer,
		index:  ix,
		data: imagefs.HTTPObject(c.http, func() string {
			g, _ := c.grants.lookup(ix.Layer)
			return g.data
		}),
		cache:  c,
		traced: make([]atomic.Uint32, len(ix.Frames)),
	}
}

func (c *frameCache) mount(ix imagefs.Index) *layer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if live := c.live[ix.Layer]; live != nil {
		live.mounts++
		return live.layer
	}
	l := c.newLayer(ix)
	fill, stopFill := context.WithCancel(c.life)
	c.live[l.digest] = &liveLayer{layer: l, mounts: 1, stopFill: stopFill}
	c.holdLocked(l.keys(), 1)
	close(c.mountWake)
	c.mountWake = make(chan struct{})
	c.background.Go(func() { c.fillLayer(fill, l) })
	return l
}

func (c *frameCache) unmount(l *layer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live[l.digest]
	if live.mounts--; live.mounts > 0 {
		return
	}
	delete(c.live, l.digest)
	c.holdLocked(l.keys(), -1)
	live.stopFill()
}

const holdBatch = 1024

func (c *frameCache) hold(keys iter.Seq[frameKey], delta int) {
	batch := make([]frameKey, 0, holdBatch)
	flush := func() {
		c.mu.Lock()
		c.holdLocked(slices.Values(batch), delta)
		c.mu.Unlock()
		batch = batch[:0]
	}
	for k := range keys {
		if batch = append(batch, k); len(batch) == holdBatch {
			flush()
		}
	}
	flush()
}

func (c *frameCache) holdLocked(keys iter.Seq[frameKey], delta int) {
	for k := range keys {
		was := c.holds[k] > 0
		if c.holds[k] += delta; c.holds[k] <= 0 {
			delete(c.holds, k)
		}
		held := c.holds[k] > 0
		if e, ok := c.frames[k]; ok && held != was {
			f := c.list(was).Remove(e).(*cachedFrame) //nolint:forcetypeassert // the lists hold *cachedFrame
			f.held = held
			c.frames[k] = c.list(held).PushFront(f)
		}
	}
}

func (c *frameCache) list(held bool) *list.List {
	if held {
		return &c.held
	}
	return &c.idle
}

func (c *frameCache) recentlyHeld(keys map[frameKey]uint32, limit int) []uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []uint32
	for e := c.held.Front(); e != nil && len(out) < limit; e = e.Next() {
		if v, ok := keys[e.Value.(*cachedFrame).key]; ok { //nolint:forcetypeassert // the lists hold *cachedFrame
			out = append(out, v)
		}
	}
	return out
}

func (c *frameCache) cached(k frameKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, stored := c.frames[k]
	if o := c.objects[k.object]; o != nil && k.frame < len(o.cacheLocked.frames) && o.cacheLocked.frames[k.frame] {
		stored = true
	}
	return stored || c.unstored[k] != nil && c.unstored[k].cacheLocked.queued
}

func (c *frameCache) read(src frameSource, frame int, p []byte, off int64) (bool, time.Duration, error) {
	k := src.key(frame)
	if f := c.touch(k); f != nil && readAt(f.path, p, off) == nil {
		return true, 0, nil
	}
	if path, _, ok := c.objectFrame(k); ok && readAt(path, p, int64(frame)*volumeFrame+off) == nil {
		return true, 0, nil
	}
	began := time.Now()
	data, hit := c.fromMemory(k)
	if !hit {
		var err error
		if data, err = c.load(src, frame); err != nil { //nolint:contextcheck // a shared fetch runs under the cache's life
			return false, 0, err
		}
	}
	if off+int64(len(p)) > int64(len(data)) {
		return false, 0, fmt.Errorf("%w: read past frame %d of %s", imagefs.ErrInvalidIndex, frame, k.object)
	}
	copy(p, data[off:])
	if hit {
		return true, 0, nil
	}
	return false, time.Since(began), nil
}

func (c *frameCache) fillLayer(ctx context.Context, l *layer) {
	fills := l.index.StreamSize <= c.fillBytes
	span, traced := c.starts.start(l.digest, "snapshotter.fill", attribute.Int("lazycloud.frames", len(l.index.Frames)), attribute.Bool("lazycloud.fills", fills))
	var fetched int64
	if fills {
		fetched = c.loadEach(ctx, func(yield func(frameSource, int) bool) {
			for i := range l.index.Frames {
				if !yield(l, i) {
					return
				}
			}
		})
	}
	if traced {
		span.SetAttributes(attribute.Int64("lazycloud.fetches", fetched))
		span.End()
	}
}

func (c *frameCache) loadEach(ctx context.Context, frames iter.Seq2[frameSource, int]) int64 {
	var loaded atomic.Int64
	var wg sync.WaitGroup
next:
	for src, i := range frames {
		if c.cached(src.key(i)) {
			continue
		}
		select {
		case c.filling <- struct{}{}:
		case <-ctx.Done():
			break next
		}
		wg.Go(func() { //nolint:contextcheck // a shared fetch runs under the cache's life
			defer func() { <-c.filling }()
			if _, err := c.load(src, i); err != nil { //nolint:contextcheck // a shared fetch runs under the cache's life
				c.log.Debug("background fetch failed", "object", src.key(i).object, "frame", i, "error", err)
				return
			}
			loaded.Add(1)
			c.queue(ctx, src.key(i))
		})
	}
	wg.Wait()
	return loaded.Load()
}

func (c *frameCache) load(src frameSource, frame int) ([]byte, error) {
	k := src.key(frame)
	v, err, _ := c.fetches.Do(k.object+"/"+strconv.Itoa(k.frame), func() (any, error) {
		if f := c.touch(k); f != nil {
			if data, err := os.ReadFile(f.path); err == nil && len(data) == src.frameLen(frame) {
				return data, nil
			}
		}
		if data, ok := c.fromMemory(k); ok {
			return data, nil
		}
		if path, n, ok := c.objectFrame(k); ok {
			if data := make([]byte, n); readAt(path, data, int64(frame)*volumeFrame) == nil {
				return data, nil
			}
		}
		ctx, cancel := context.WithTimeout(c.life, fetchTimeout)
		defer cancel()
		select {
		case c.slots <- struct{}{}:
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for a fetch slot: %w", ctx.Err())
		}
		defer func() { <-c.slots }()
		data, err := src.fetch(ctx, frame)
		if err != nil {
			return nil, err
		}
		if o, ok := src.(objectSource); ok {
			c.holdFrame(o, k, data)
		} else if err := c.store(k, data); err != nil {
			c.log.WarnContext(ctx, "frame cache write failed", "object", k.object, "frame", k.frame, "error", err)
		}
		return data, nil
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // the source names the frame
	}
	return v.([]byte), nil //nolint:forcetypeassert // the function returns []byte
}

func retry(ctx context.Context, attempt func() error) error {
	var err error
	for n := range fetchAttempts {
		if n > 0 {
			select {
			case <-time.After(200 * time.Millisecond * time.Duration(n*n)):
			case <-ctx.Done():
				return err
			}
		}
		if err = attempt(); err == nil || !retryable(err) {
			return err
		}
	}
	return err
}

func retryable(err error) bool {
	if errors.Is(err, errNoGrant) || errors.Is(err, imagefs.ErrInvalidIndex) || errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var status *imagefs.StatusError
	if errors.As(err, &status) {
		return status.StatusCode >= 500 || status.StatusCode == 429 || status.StatusCode == 403 || status.StatusCode == 400
	}
	return true
}

func (c *frameCache) holdFrame(src objectSource, k frameKey, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := &unstored{src: src, data: data}
	c.unstored[k] = u
	select {
	case c.writes <- k:
		u.cacheLocked.queued = true
	default:
		c.keepLocked(k)
	}
}

func (c *frameCache) keepLocked(k frameKey) {
	c.kept = append(slices.DeleteFunc(c.kept, func(old frameKey) bool { return old == k }), k)
	for len(c.kept) > keptFrames {
		if old := c.kept[0]; c.unstored[old] != nil && !c.unstored[old].cacheLocked.queued {
			delete(c.unstored, old)
		}
		c.kept = c.kept[1:]
	}
}

func (c *frameCache) fromMemory(k frameKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if u := c.unstored[k]; u != nil {
		return u.data, true
	}
	return nil, false
}

func (c *frameCache) queue(ctx context.Context, k frameKey) {
	c.mu.Lock()
	u := c.unstored[k]
	queued := u != nil && u.cacheLocked.queued
	c.mu.Unlock()
	if u == nil || queued {
		return
	}
	select {
	case c.writes <- k:
	case <-ctx.Done():
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	u.cacheLocked.queued = true
	c.kept = slices.DeleteFunc(c.kept, func(old frameKey) bool { return old == k })
}

func (c *frameCache) write() {
	for {
		var k frameKey
		select {
		case <-c.life.Done():
			return
		case k = <-c.writes:
		}
		c.mu.Lock()
		u := c.unstored[k]
		c.mu.Unlock()
		if u == nil {
			continue
		}
		if err := c.storeObjectFrame(u.src, k, u.data); err != nil {
			c.log.Warn("frame cache write failed", "object", k.object, "frame", k.frame, "error", err)
		}
		c.mu.Lock()
		if c.unstored[k] == u {
			delete(c.unstored, k)
		}
		c.mu.Unlock()
	}
}

func (c *frameCache) store(k frameKey, data []byte) error {
	c.mu.Lock()
	evicted := c.evictLocked(victims{}, int64(len(data)), nil)
	c.mu.Unlock()
	c.remove(evicted)
	file, err := os.CreateTemp(c.dir, "frame-")
	if err != nil {
		return fmt.Errorf("store frame: %w", err)
	}
	_, err = file.Write(data)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return fmt.Errorf("store frame: %w", err)
	}
	c.keep(k, file.Name(), int64(len(data)), int64(len(data)))
	return nil
}

func (c *frameCache) take(dir, prefix string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		c.log.Warn("reading frames to cache failed", "dir", dir, "error", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		info, err := entry.Info()
		if _, nameErr := hostproto.ParseSHA256(name); err != nil || nameErr != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(c.dir, "frame-"+name+"-"+strconv.FormatUint(c.taken.Add(1), 10))
		if err := os.Rename(filepath.Join(dir, name), path); err != nil {
			c.log.Warn("moving a frame into the cache failed", "frame", name, "error", err)
			continue
		}
		c.keep(frameKey{object: prefix + name}, path, info.Size(), 0)
	}
}

func (c *frameCache) keep(k frameKey, path string, size, written int64) {
	c.mu.Lock()
	var evicted victims
	if e, ok := c.frames[k]; ok {
		evicted.frames = append(evicted.frames, c.unlinkLocked(e))
	}
	c.linkLocked(&cachedFrame{key: k, path: path, size: size, used: time.Now()}, true)
	c.free -= written
	evicted = c.evictLocked(evicted, 0, nil)
	c.mu.Unlock()
	c.remove(evicted)
}

func (c *frameCache) evictLocked(evicted victims, incoming int64, keep *storedObject) victims {
	short := c.reserve - c.free + incoming
	for c.used+incoming > c.limit || short > 0 {
		var frame *list.Element
		if c.idle.Len() > 0 {
			frame = c.idle.Back()
		}
		object := c.objectList.Back()
		if object != nil && object.Value == keep {
			object = nil
		}
		switch {
		case object != nil && (frame == nil || object.Value.(*storedObject).cacheLocked.used.Before(frame.Value.(*cachedFrame).used)): //nolint:forcetypeassert // the lists hold their own types
			o := object.Value.(*storedObject) //nolint:forcetypeassert // objectList holds *storedObject
			c.unlistObjectLocked(o)
			short -= o.cacheLocked.stored
			evicted.objects = append(evicted.objects, o)
			continue
		case frame == nil && c.held.Len() > 0:
			frame = c.held.Back()
		case frame == nil:
			return evicted
		}
		f := c.unlinkLocked(frame)
		short -= f.size
		evicted.frames = append(evicted.frames, f)
	}
	return evicted
}

func (c *frameCache) freeBytes() int64 {
	var st unix.Statfs_t
	if err := unix.Statfs(c.dir, &st); err != nil {
		c.log.Warn("reading the cache volume's free space failed", "error", err)
		return c.reserve
	}
	return int64(st.Bavail) * st.Bsize //nolint:gosec // block counts fit an int64
}

func (c *frameCache) trim(ctx context.Context) {
	tick := time.NewTicker(trimEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		free := c.freeBytes()
		c.mu.Lock()
		c.free = free
		evicted := c.evictLocked(victims{}, 0, nil)
		c.mu.Unlock()
		c.remove(evicted)
	}
}

func (c *frameCache) remove(evicted victims) {
	var freed int64
	var kept []*cachedFrame
	for _, f := range evicted.frames {
		if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			c.log.Warn("evicting a cached frame failed", "object", f.key.object, "frame", f.key.frame, "error", err)
			kept = append(kept, f)
			continue
		}
		freed += f.size
	}
	for _, o := range evicted.objects {
		freed += c.removeObject(o)
	}
	if len(evicted.frames) == 0 && len(evicted.objects) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.free += freed
	for _, f := range kept {
		c.linkLocked(f, false)
	}
}

func (c *frameCache) linkLocked(f *cachedFrame, recent bool) {
	f.held = c.holds[f.key] > 0
	if recent {
		c.frames[f.key] = c.list(f.held).PushFront(f)
	} else if e := c.list(f.held).PushBack(f); c.frames[f.key] == nil {
		c.frames[f.key] = e
	}
	c.used += f.size
}

func (c *frameCache) unlinkLocked(e *list.Element) *cachedFrame {
	f := e.Value.(*cachedFrame) //nolint:forcetypeassert // the lists hold *cachedFrame
	c.list(f.held).Remove(e)
	if c.frames[f.key] == e {
		delete(c.frames, f.key)
	}
	c.used -= f.size
	return f
}

func (c *frameCache) touch(k frameKey) *cachedFrame {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.frames[k]
	if !ok {
		return nil
	}
	f := e.Value.(*cachedFrame) //nolint:forcetypeassert // the lists hold *cachedFrame
	f.used = time.Now()
	c.list(f.held).MoveToFront(e)
	return f
}

func readAt(path string, p []byte, off int64) error {
	f, err := os.Open(path) //nolint:gosec // a file of the cache
	if err != nil {
		return fmt.Errorf("open cached frame: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.ReadAt(p, off); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("cached frame %s is short", path)
		}
		return fmt.Errorf("read cached frame: %w", err)
	}
	return nil
}
