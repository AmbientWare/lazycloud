package agent

import (
	"slices"
	"sync"
	"time"
)

const (
	cancelledRetention = 10 * time.Minute
	maxCancelled       = 4096
)

type attempts struct {
	slots int

	mu         sync.Mutex
	active     map[string]struct{}
	completing map[string]struct{}
	cancelled  cancelledAttempts
}

func newAttempts(slots int) *attempts {
	return &attempts{
		slots:      slots,
		active:     make(map[string]struct{}),
		completing: make(map[string]struct{}),
		cancelled:  cancelledAttempts{at: make(map[string]time.Time)},
	}
}

func (s *attempts) reconcile(reported, queued []string, now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	active := map[string]struct{}{}
	for _, attempt := range reported {
		if !s.cancelled.has(attempt, now) {
			active[attempt] = struct{}{}
		}
	}
	for _, attempt := range queued {
		active[attempt] = struct{}{}
	}
	for attempt := range s.completing {
		active[attempt] = struct{}{}
	}
	s.active = active
	return len(active)
}

func (s *attempts) free() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slots - len(s.active)
}

func (s *attempts) running() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := make([]string, 0, len(s.active))
	for attempt := range s.active {
		running = append(running, attempt)
	}
	slices.Sort(running)
	return running
}

func (s *attempts) claim(attempt string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelled.has(attempt, now) {
		return false
	}
	s.active[attempt] = struct{}{}
	return true
}

func (s *attempts) cancel(attempt string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelled.add(attempt, now)
	delete(s.active, attempt)
}

func (s *attempts) finish(attempt string) (wanted, completing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, running := s.active[attempt]
	_, completing = s.completing[attempt]
	if !running || completing {
		return false, completing
	}
	s.completing[attempt] = struct{}{}
	return true, false
}

func (s *attempts) done(attempt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, attempt)
	delete(s.completing, attempt)
}

func (s *attempts) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = map[string]struct{}{}
}

type cancelledAttempts struct {
	at    map[string]time.Time
	order []string
}

func (s *cancelledAttempts) add(attempt string, now time.Time) {
	if _, known := s.at[attempt]; known {
		return
	}
	for len(s.order) > 0 && (len(s.order) >= maxCancelled || now.Sub(s.at[s.order[0]]) >= cancelledRetention) {
		delete(s.at, s.order[0])
		s.order = s.order[1:]
	}
	s.at[attempt] = now
	s.order = append(s.order, attempt)
}

func (s *cancelledAttempts) has(attempt string, now time.Time) bool {
	at, known := s.at[attempt]
	return known && now.Sub(at) < cancelledRetention
}
