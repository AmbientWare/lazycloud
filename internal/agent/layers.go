package agent

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	grantTimeout  = 10 * time.Second
	minGrantRetry = time.Second
	maxGrantRetry = 30 * time.Second
	traceWindow   = 60 * time.Second
)

type layerSources struct {
	client *layersource.Client
	wake   chan struct{}

	mu      sync.Mutex
	pending map[string]*imagefsproto.LayerGrant

	smu      sync.Mutex
	startups map[string]*startup
}

func newLayerSources(client *layersource.Client) *layerSources {
	return &layerSources{
		client: client, wake: make(chan struct{}, 1),
		pending: map[string]*imagefsproto.LayerGrant{}, startups: map[string]*startup{},
	}
}

func (l *layerSources) grant(ctx context.Context, name string, layers []*imagefsproto.LayerGrant) error {
	if len(layers) == 0 {
		return nil
	}
	l.smu.Lock()
	l.shareLocked(name, layersOf(layers))
	l.smu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, grantTimeout)
	defer cancel()
	return l.client.Grant(ctx, name, layers) //nolint:wrapcheck // The client names the call.
}

func (l *layerSources) refresh(layers []*imagefsproto.LayerGrant) {
	l.queue(layers)
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *layerSources) queue(grants []*imagefsproto.LayerGrant) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, g := range grants {
		expires := g.GetExpiresAt().AsTime()
		if !expires.After(now) {
			continue
		}
		if old, ok := l.pending[g.GetDiffId()]; !ok || expires.After(old.GetExpiresAt().AsTime()) {
			l.pending[g.GetDiffId()] = g
		}
	}
}

func (l *layerSources) take() []*imagefsproto.LayerGrant {
	l.mu.Lock()
	defer l.mu.Unlock()
	grants := slices.Collect(maps.Values(l.pending))
	clear(l.pending)
	return grants
}

func (l *layerSources) refreshLoop(ctx context.Context, log *slog.Logger) {
	retry := minGrantRetry
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		}
		for grants := l.take(); len(grants) > 0; grants = l.take() {
			call, cancel := context.WithTimeout(ctx, grantTimeout)
			err := l.client.Grant(call, "", grants)
			cancel()
			if err == nil {
				retry = minGrantRetry
				continue
			}
			if ctx.Err() != nil {
				return
			}
			log.Error("refreshing layer grants failed; retrying", "layers", len(grants), "retry_in", retry, "error", err)
			l.queue(grants)
			if !hostproto.Sleep(ctx, retry) {
				return
			}
			retry = min(2*retry, maxGrantRetry)
		}
	}
}

func layersOf(grants []*imagefsproto.LayerGrant) []imagefs.Digest {
	out := make([]imagefs.Digest, len(grants))
	for n, g := range grants {
		out[n] = imagefs.Digest(g.GetDiffId())
	}
	return out
}

type startup struct {
	layers      []imagefs.Digest
	prefetching bool
	tracing     bool
	began       time.Time
	shared      bool
	released    chan struct{}
}

func (l *layerSources) shareLocked(name string, layers []imagefs.Digest) bool {
	shared := false
	for id, other := range l.startups {
		if id != name && slices.ContainsFunc(layers, func(d imagefs.Digest) bool { return slices.Contains(other.layers, d) }) {
			other.shared, shared = true, true
		}
	}
	return shared
}

func (l *layerSources) begin(container string, layers []imagefs.Digest) bool {
	l.smu.Lock()
	defer l.smu.Unlock()
	shared := l.shareLocked(container, layers)
	l.startups[container] = &startup{layers: layers, began: time.Now(), shared: shared, released: make(chan struct{})}
	return shared
}

type startupTracing int

const (
	startupUntraced startupTracing = iota
	startupTraced
)

type traceVerdict string

const (
	traceKept            traceVerdict = ""
	traceNeverBegan      traceVerdict = "the container was released before its trace began"
	traceExitedUnserved  traceVerdict = "the container exited before it was served"
	traceReadsIndistinct traceVerdict = "the snapshotter could not tell its reads from others'"
	traceLayerShared     traceVerdict = "another start shares a layer"
	traceReadNothing     traceVerdict = "it read nothing"
)

func (l *layerSources) start(ctx context.Context, log *slog.Logger, container string, spec *hostproto.StartContainer) (startupTracing, error) {
	if len(spec.GetLayers()) == 0 {
		return startupUntraced, nil
	}
	layers := layersOf(spec.GetLayers())
	shared := l.begin(container, layers)
	ctx, span := telemetry.Start(ctx, "agent.layer_grant", trace.WithAttributes(attribute.Int("lazycloud.layers", len(layers)),
		attribute.Int("lazycloud.prefetch_frames", len(spec.GetPrefetch().GetReads())), attribute.Bool("lazycloud.shared", shared)))
	ctx, cancel := context.WithTimeout(ctx, grantTimeout)
	defer cancel()
	if err := l.client.Grant(ctx, container, spec.GetLayers()); err != nil {
		telemetry.Fail(span, err)
		return startupUntraced, err //nolint:wrapcheck // The client names the call.
	}
	defer span.End()
	prefetching := false
	if reads := spec.GetPrefetch().GetReads(); len(reads) > 0 {
		if err := l.client.Prefetch(ctx, container, layers, reads); err != nil {
			log.Warn("prefetching the image failed", "error", err)
		} else {
			prefetching = true
		}
	}
	tracing := spec.GetRecordTrace() && !shared
	if tracing {
		if err := l.client.StartTrace(ctx, container, layers); err != nil {
			log.Warn("tracing the image's startup reads failed", "error", err)
			tracing = false
		}
	}
	l.smu.Lock()
	if s, ok := l.startups[container]; ok {
		s.prefetching, s.tracing = prefetching, tracing
	}
	l.smu.Unlock()
	if !tracing {
		return startupUntraced, nil
	}
	return startupTraced, nil
}

func (l *layerSources) await(ctx context.Context, log *slog.Logger, container string, served <-chan struct{}) *hostproto.ImageTrace {
	l.smu.Lock()
	s, ok := l.startups[container]
	l.smu.Unlock()
	verdict := traceNeverBegan
	if ok {
		timer := time.NewTimer(time.Until(s.began.Add(traceWindow)))
		defer timer.Stop()
		verdict = traceKept
		select {
		case <-served:
		case <-timer.C:
		case <-s.released:
			select {
			case <-served:
			default:
				verdict = traceExitedUnserved
			}
		case <-ctx.Done():
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, grantTimeout)
	defer cancel()
	reads, complete, err := l.client.EndTrace(ctx, container)
	if err != nil {
		log.Warn("ending the startup read trace failed", "error", err)
		return nil
	}
	if verdict == traceKept {
		l.smu.Lock()
		shared := s.shared
		l.smu.Unlock()
		switch {
		case !complete:
			verdict = traceReadsIndistinct
		case shared:
			verdict = traceLayerShared
		case len(reads) == 0:
			verdict = traceReadNothing
		}
	}
	if verdict != traceKept {
		log.Info("startup trace dropped", "reason", string(verdict))
		return nil
	}
	return &hostproto.ImageTrace{Reads: reads}
}

func (l *layerSources) release(ctx context.Context, log *slog.Logger, container string) {
	l.smu.Lock()
	s, ok := l.startups[container]
	delete(l.startups, container)
	prefetching := false
	if ok {
		close(s.released)
		prefetching = s.prefetching
	}
	l.smu.Unlock()
	if !prefetching {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, grantTimeout)
	defer cancel()
	if err := l.client.StopPrefetch(ctx, container); err != nil {
		log.Warn("stopping the prefetch failed", "error", err)
	}
}
