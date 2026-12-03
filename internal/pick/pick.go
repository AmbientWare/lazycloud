// Package pick holds dependency-free generic value helpers: an optional's
// value or its fallback, nil for a zero value, an empty slice for nil, the
// earlier or later of two times, integer and duration arithmetic, and a
// bounded read.
package pick

import (
	"errors"
	"fmt"
	"io"
	"math"
	"time"
)

// ErrTooLarge means a reader held more bytes than ReadAtMost allowed.
var ErrTooLarge = errors.New("too large")

// ReadAtMost reads r to its end, or fails with ErrTooLarge once r holds more
// than limit bytes.
func ReadAtMost(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err //nolint:wrapcheck // Callers name what they read.
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, limit)
	}
	return data, nil
}

func Value[T any](p *T) T {
	var zero T
	return Or(p, zero)
}

func Or[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}

func NilIfZero[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

// NonNil is s, or an empty slice for a nil s, which JSON writes as [] rather
// than null.
func NonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func Earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func Later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Doubled is first doubled n times, capped at limit.
func Doubled(first, limit time.Duration, n int) time.Duration {
	d := first
	for range n {
		if d > limit/2 {
			return limit
		}
		d *= 2
	}
	return min(d, limit)
}

// ClampInt32 is v limited to the range of a protocol int32 field.
func ClampInt32[T ~int | ~int64](v T) int32 {
	return int32(max(math.MinInt32, min(int64(v), math.MaxInt32))) //nolint:gosec // Clamped to the int32 range.
}

// CeilDiv is n/d rounded up, for positive d.
func CeilDiv[T ~int | ~int64](n, d T) T { return (n + d - 1) / d }
