package supervisor

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const outputLimit = 4 << 20

type outbox struct {
	mu     sync.Mutex
	items  []*hostproto.SupervisorMessage
	output int
	wake   chan struct{}
	space  chan struct{}
}

func newOutbox() *outbox {
	return &outbox{wake: make(chan struct{}, 1), space: make(chan struct{})}
}

func (o *outbox) push(m *hostproto.SupervisorMessage) {
	o.mu.Lock()
	o.items = append(o.items, m)
	o.output += len(m.GetOutput().GetData())
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *outbox) front() *hostproto.SupervisorMessage {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.items) == 0 {
		return nil
	}
	return o.items[0]
}

func (o *outbox) pop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.output -= len(o.items[0].GetOutput().GetData())
	o.items[0] = nil
	o.items = o.items[1:]
	if o.output < outputLimit {
		close(o.space)
		o.space = make(chan struct{})
	}
}

// dropSlotStates forgets what was to be said of the slots, before a
// SlotsReady that says it as of now.
func (o *outbox) dropSlotStates() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.items = slices.DeleteFunc(o.items, func(m *hostproto.SupervisorMessage) bool {
		return m.GetReady() != nil || m.GetStarting() != nil
	})
}

func (o *outbox) unreportedAttempts() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var attempts []string
	for _, m := range o.items {
		if finished := m.GetFinished(); finished.GetOutcome() != nil {
			attempts = append(attempts, finished.GetAttemptId())
		}
	}
	return attempts
}

func (o *outbox) empty() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.items) == 0
}

func (o *outbox) waitOutputSpace(ctx context.Context) error {
	for {
		o.mu.Lock()
		if o.output < outputLimit {
			o.mu.Unlock()
			return nil
		}
		space := o.space
		o.mu.Unlock()
		select {
		case <-space:
		case <-ctx.Done():
			return fmt.Errorf("wait for output space: %w", ctx.Err())
		}
	}
}
