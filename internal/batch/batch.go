// Package batch owns the loop that collects values from a queue and writes
// them in batches.
package batch

import (
	"context"
	"time"
)

func Run[T any](ctx context.Context, in <-chan T, every, last time.Duration,
	take func(T) (wait time.Duration, due bool), flush func(ctx context.Context, final bool),
) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	soon := time.NewTimer(every)
	soon.Stop()
	defer soon.Stop()
	var soonC <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			for drained := false; !drained; {
				select {
				case v := <-in:
					take(v)
				default:
					drained = true
				}
			}
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), last)
			defer cancel()
			flush(final, true)
			return
		case v := <-in:
			wait, due := take(v)
			switch {
			case !due:
			case wait <= 0:
				soonC = nil
				flush(ctx, false)
			case soonC == nil:
				soon.Reset(wait)
				soonC = soon.C
			}
		case <-soonC:
			soonC = nil
			flush(ctx, false)
		case <-ticker.C:
			flush(ctx, false)
		}
	}
}
