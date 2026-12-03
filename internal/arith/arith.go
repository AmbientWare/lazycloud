// Package arith holds dependency-free arithmetic: rounded-up division, a
// clamp to the int32 range and a capped doubling of a duration.
package arith

import (
	"math"
	"time"
)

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
	return int32(max(math.MinInt32, min(int64(v), math.MaxInt32)))
}

// CeilDiv is n/d rounded up, for positive d.
func CeilDiv[T ~int | ~int64](n, d T) T { return (n + d - 1) / d }
