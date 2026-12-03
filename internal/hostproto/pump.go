package hostproto

import "context"

// Pump passes each message recv returns to out until ctx ends or recv
// fails, and then leaves that failure in failed, which needs room for it.
func Pump[M any](ctx context.Context, recv func() (M, error), out chan<- M, failed chan<- error) {
	for {
		msg, err := recv()
		if err != nil {
			failed <- err
			return
		}
		select {
		case out <- msg:
		case <-ctx.Done():
			return
		}
	}
}
