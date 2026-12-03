package snapshotter

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
)

const (
	maxTraces         = 64
	maxName           = 128
	traceLife         = 15 * time.Minute
	maxPrefetches     = 16
	prefetchLife      = 5 * time.Minute
	prefetchMountWait = 30 * time.Second
)

type trace struct {
	layers  map[imagefs.Digest]uint32
	seen    map[frameKey]struct{}
	result  *imagefsproto.EndTraceResponse
	expires time.Time
}

// A FUSE read cannot be tied to a container, and a read reaches FUSE only
// when the page cache of its mount misses.
type tracer struct {
	gen atomic.Uint32

	mu     sync.Mutex
	traces map[string]*trace
}

func (t *tracer) expireLocked(now time.Time) {
	for name, tr := range t.traces {
		if !now.Before(tr.expires) {
			delete(t.traces, name)
		}
	}
}

func (t *tracer) record(l *layer, frame int) {
	if l.traced[frame].Load() == t.gen.Load() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(time.Now())
	k := l.key(frame)
	for _, tr := range t.traces {
		position, ok := tr.layers[l.digest]
		if _, read := tr.seen[k]; !ok || read || len(tr.result.Reads) >= imagefs.MaxTraceReads {
			continue
		}
		tr.seen[k] = struct{}{}
		tr.result.Reads = append(tr.result.Reads, &imagefsproto.FrameRead{Layer: position, Frame: uint32(frame)}) //nolint:gosec // frame numbers are below imagefs's frame bound
	}
	l.traced[frame].Store(t.gen.Load())
}

func (t *tracer) claim(name string, layers []imagefs.Digest) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.claimLocked(name, layers)
}

func (t *tracer) claimLocked(name string, layers []imagefs.Digest) bool {
	shared := false
	for other, tr := range t.traces {
		if other != name && slices.ContainsFunc(layers, func(l imagefs.Digest) bool { _, ok := tr.layers[l]; return ok }) {
			tr.result.Complete = false
			shared = true
		}
	}
	return shared
}

func (c *frameCache) startTrace(name string, layers []imagefs.Digest) error {
	c.mu.Lock()
	complete := !slices.ContainsFunc(layers, func(l imagefs.Digest) bool { return c.live[l] != nil })
	c.mu.Unlock()
	t := c.traces
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(time.Now())
	if _, ok := t.traces[name]; !ok && len(t.traces) >= maxTraces {
		return status.Errorf(codes.ResourceExhausted, "%d traces are recording", len(t.traces))
	}
	delete(t.traces, name)
	tr := &trace{layers: make(map[imagefs.Digest]uint32, len(layers)), seen: make(map[frameKey]struct{}), expires: time.Now().Add(traceLife)}
	for i, l := range slices.Backward(layers) {
		tr.layers[l] = uint32(i) //nolint:gosec // at most maxGrantsPerCall layers
	}
	tr.result = &imagefsproto.EndTraceResponse{Complete: !t.claimLocked(name, layers) && complete}
	t.traces[name] = tr
	t.gen.Add(1)
	return nil
}

func (t *tracer) end(name string) (*imagefsproto.EndTraceResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(time.Now())
	tr, ok := t.traces[name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no trace %q is recording", name)
	}
	delete(t.traces, name)
	return tr.result, nil
}

func (c *frameCache) prefetch(name string, reads []frameKey, parent oteltrace.SpanContext) error {
	reads = reads[:min(len(reads), int(c.limit/imagefs.FrameSize/4))]
	ctx, cancel := context.WithTimeout(c.life, prefetchLife)
	stop := &cancel
	c.pmu.Lock()
	if old, ok := c.prefetches[name]; ok {
		(*old)()
	} else if len(c.prefetches) >= maxPrefetches {
		c.pmu.Unlock()
		cancel()
		return status.Errorf(codes.ResourceExhausted, "%d prefetches are running", maxPrefetches)
	}
	c.prefetches[name] = stop
	c.pmu.Unlock()
	c.background.Go(func() { //nolint:contextcheck // a prefetch lives with the cache, not the call
		defer func() {
			cancel()
			c.pmu.Lock()
			if c.prefetches[name] == stop {
				delete(c.prefetches, name)
			}
			c.pmu.Unlock()
		}()
		began := time.Now()
		mounting, stopWaiting := context.WithTimeout(ctx, prefetchMountWait)
		defer stopWaiting()
		seen := make(map[imagefs.Digest]bool)
		fetched := c.loadEach(ctx, func(yield func(frameSource, int) bool) {
			for _, r := range reads {
				l := c.awaitMount(mounting, imagefs.Digest(r.object), seen)
				if ctx.Err() != nil || (l != nil && r.frame < len(l.index.Frames) && !yield(l, r.frame)) {
					return
				}
			}
		})
		if parent.IsSampled() {
			c.starts.span(parent, "snapshotter.prefetch", oteltrace.WithTimestamp(began), oteltrace.WithAttributes(attribute.Int("lazycloud.frames", len(reads)),
				attribute.Int64("lazycloud.fetches", fetched), attribute.Bool("lazycloud.stopped", ctx.Err() != nil))).End()
		}
		c.log.Info("prefetch ended", "frames", len(reads), "fetched", fetched, "seconds", time.Since(began).Seconds(), "error", ctx.Err())
	})
	return nil
}

func (c *frameCache) stopPrefetch(name string) {
	c.pmu.Lock()
	defer c.pmu.Unlock()
	if stop, ok := c.prefetches[name]; ok {
		(*stop)()
		delete(c.prefetches, name)
	}
}

func (c *frameCache) awaitMount(ctx context.Context, digest imagefs.Digest, seen map[imagefs.Digest]bool) *layer {
	for {
		c.mu.Lock()
		live, wake := c.live[digest], c.mountWake
		c.mu.Unlock()
		if live != nil {
			seen[digest] = true
			return live.layer
		}
		if seen[digest] {
			return nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return nil
		}
	}
}
