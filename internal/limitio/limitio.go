// Package limitio reads a stream whole up to a byte limit.
package limitio

import (
	"errors"
	"fmt"
	"io"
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
