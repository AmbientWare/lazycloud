// Package pick holds dependency-free choice helpers: an optional's value or
// its fallback, nil for a zero value, an empty slice for nil, and the earlier
// or later of two times.
package pick

import "time"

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

func EarlierSet(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

func Later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
