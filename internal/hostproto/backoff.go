package hostproto

import (
	"time"

	"github.com/AmbientWare/lazycloud/internal/arith"
)

// Backoff is a retry delay that starts at first and doubles up to limit.
type Backoff struct {
	first, limit time.Duration
	attempts     int
}

func NewBackoff(first, limit time.Duration) Backoff {
	return Backoff{first: first, limit: limit}
}

// Next is the delay before the next attempt.
func (b *Backoff) Next() time.Duration {
	d := arith.Doubled(b.first, b.limit, b.attempts)
	if d < b.limit {
		b.attempts++
	}
	return d
}

// Reset starts the delays over at first.
func (b *Backoff) Reset() {
	b.attempts = 0
}
