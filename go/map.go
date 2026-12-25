package lazycloud

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// MaxMapTTL is the longest a map entry lives, and how long one lives unless
// SetTTL says otherwise.
const MaxMapTTL = 7 * 24 * time.Hour

func (m Map[V]) path(operation ...string) []string {
	return append([]string{"maps", m.Name}, operation...)
}

// Set writes a key that expires after MaxMapTTL. The first one creates the map.
func (m Map[V]) Set(ctx context.Context, key string, value V) error {
	return m.SetTTL(ctx, key, value, MaxMapTTL)
}

// SetTTL writes a key that expires after ttl, in whole seconds rounded up. A
// key with a ttl of zero never expires.
func (m Map[V]) SetTTL(ctx context.Context, key string, value V, ttl time.Duration) error {
	if ttl < 0 || ttl > MaxMapTTL {
		return fmt.Errorf("map %s: a ttl is from 0 to %s, not %s", m.Name, MaxMapTTL, ttl)
	}
	stored, err := encodeStored("map", m.Name, value)
	if err != nil {
		return err
	}
	seconds := int((ttl + time.Second - 1) / time.Second)
	return tell(ctx, apiRequest{
		method: http.MethodPut, path: m.path("entries", key),
		body: api.SetMapEntryRequest{Value: stored, TtlSeconds: &seconds},
	})
}

// Get reads a key, or returns false when the map does not have it.
func (m Map[V]) Get(ctx context.Context, key string) (V, bool, error) {
	var none V
	entry, err := ask[api.MapEntry](ctx, apiRequest{method: http.MethodGet, path: m.path("entries", key)})
	if hasCode(err, CodeNotFound) {
		return none, false, nil
	}
	if err != nil {
		return none, false, err
	}
	value, err := decodeStored[V]("map", m.Name, entry.Value)
	return value, err == nil, err
}

// Has is whether the map has a key.
func (m Map[V]) Has(ctx context.Context, key string) (bool, error) {
	_, err := ask[api.MapEntry](ctx, apiRequest{method: http.MethodGet, path: m.path("entries", key)})
	if hasCode(err, CodeNotFound) {
		return false, nil
	}
	return err == nil, err
}

// DeleteKey removes a key. The error has CodeNotFound when the map does not
// have it.
func (m Map[V]) DeleteKey(ctx context.Context, key string) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: m.path("entries", key)})
}

// Keys yields the map's keys.
func (m Map[V]) Keys(ctx context.Context) iter.Seq2[string, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: m.path("keys")},
		func(page api.MapKeyPage) ([]string, *string) { return page.Keys, page.NextCursor })
}

// Len is how many keys the map has.
func (m Map[V]) Len(ctx context.Context) (int64, error) {
	info, err := ask[api.MapInfo](ctx, apiRequest{method: http.MethodGet, path: m.path()})
	return info.Count, err
}

// Delete removes the map and what it holds.
func (m Map[V]) Delete(ctx context.Context) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: m.path()})
}
