package snapshotter

import (
	"context"
	"net/url"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
)

const maxGrantsPerCall = 4096

type layerURLs struct{ index, data string }

type grants[K comparable, V any] struct {
	mu    sync.Mutex
	byKey map[K]expiring[V]
}

type expiring[V any] struct {
	value   V
	expires time.Time
}

func (g *grants[K, V]) lookup(k K) (V, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	current, ok := g.byKey[k]
	if !ok || !time.Now().Before(current.expires) {
		var none V
		return none, false
	}
	return current.value, true
}

func (g *grants[K, V]) put(k K, expires time.Time, value func() V) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for key, current := range g.byKey {
		if !now.Before(current.expires) {
			delete(g.byKey, key)
		}
	}
	if current, ok := g.byKey[k]; !ok || !current.expires.After(expires) {
		if g.byKey == nil {
			g.byKey = map[K]expiring[V]{}
		}
		g.byKey[k] = expiring[V]{value: value(), expires: expires}
	}
}

func (g *grants[K, V]) drop(k K) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.byKey, k)
}

type layerSources struct {
	imagefsproto.UnimplementedLayerSourcesServer
	cache *frameCache
}

// Grant validates every grant before it records any, so a refused call
// changes nothing.
func (s layerSources) Grant(ctx context.Context, request *imagefsproto.GrantRequest) (*imagefsproto.GrantResponse, error) {
	ids := make([]string, len(request.GetLayers()))
	for i, l := range request.GetLayers() {
		ids[i] = l.GetDiffId()
	}
	layers, err := digestsIn(ids)
	if err != nil {
		return nil, err
	}
	for i, l := range request.GetLayers() {
		if !httpURL(l.GetIndexUrl()) || !httpURL(l.GetDataUrl()) || l.GetExpiresAt() == nil {
			return nil, status.Errorf(codes.InvalidArgument, "layer %s needs absolute HTTP index and data URLs and an expiry", layers[i])
		}
	}
	for i, l := range request.GetLayers() {
		s.cache.grants.put(layers[i], l.GetExpiresAt().AsTime(), func() layerURLs { return layerURLs{index: l.GetIndexUrl(), data: l.GetDataUrl()} })
	}
	if request.GetName() != "" {
		s.cache.traces.claim(request.GetName(), layers)
	}
	s.cache.starts.begin(request.GetName(), incomingParent(ctx), layers)
	return &imagefsproto.GrantResponse{}, nil
}

func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func (s layerSources) Prefetch(ctx context.Context, request *imagefsproto.PrefetchRequest) (*imagefsproto.PrefetchResponse, error) {
	layers, err := namedLayers(request.GetName(), request.GetLayers())
	if err != nil {
		return nil, err
	}
	if len(request.GetReads()) > imagefs.MaxTraceReads {
		return nil, status.Errorf(codes.InvalidArgument, "a prefetch names at most %d frames", imagefs.MaxTraceReads)
	}
	reads := make([]frameKey, len(request.GetReads()))
	for i, r := range request.GetReads() {
		if int(r.GetLayer()) >= len(layers) {
			return nil, status.Errorf(codes.InvalidArgument, "read %d names layer %d of %d", i, r.GetLayer(), len(layers))
		}
		reads[i] = frameKey{object: string(layers[r.GetLayer()]), frame: int(r.GetFrame())}
	}
	s.cache.traces.claim(request.GetName(), layers)
	//nolint:contextcheck // a prefetch lives with the cache, not the call
	return &imagefsproto.PrefetchResponse{}, s.cache.prefetch(request.GetName(), reads, incomingParent(ctx))
}

func (s layerSources) StopPrefetch(_ context.Context, request *imagefsproto.StopPrefetchRequest) (*imagefsproto.StopPrefetchResponse, error) {
	s.cache.stopPrefetch(request.GetName())
	return &imagefsproto.StopPrefetchResponse{}, nil
}

func (s layerSources) StartTrace(_ context.Context, request *imagefsproto.StartTraceRequest) (*imagefsproto.StartTraceResponse, error) {
	layers, err := namedLayers(request.GetName(), request.GetLayers())
	if err != nil {
		return nil, err
	}
	return &imagefsproto.StartTraceResponse{}, s.cache.startTrace(request.GetName(), layers)
}

func (s layerSources) EndTrace(_ context.Context, request *imagefsproto.EndTraceRequest) (*imagefsproto.EndTraceResponse, error) {
	return s.cache.traces.end(request.GetName())
}

func namedLayers(name string, layers []string) ([]imagefs.Digest, error) {
	if name == "" || len(name) > maxName {
		return nil, status.Errorf(codes.InvalidArgument, "a name has 1 to %d bytes", maxName)
	}
	return digestsIn(layers)
}

func digestsIn(layers []string) ([]imagefs.Digest, error) {
	if len(layers) > maxGrantsPerCall {
		return nil, status.Errorf(codes.InvalidArgument, "a call names at most %d layers", maxGrantsPerCall)
	}
	out := make([]imagefs.Digest, len(layers))
	for i, raw := range layers {
		out[i] = imagefs.Digest(raw)
		if err := out[i].Check(); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	return out, nil
}
