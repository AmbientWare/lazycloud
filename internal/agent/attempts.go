package agent

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	cancelledRetention = 10 * time.Minute
	maxCancelled       = 4096
)

type attemptPhase int

const (
	attemptRunning attemptPhase = iota
	attemptCompleting
	// attemptCancelling holds its slot until the supervisor answers the cancel.
	attemptCancelling
)

type attempts struct {
	slots int

	mu       sync.Mutex
	active   map[string]attemptPhase
	starting int
	// answersCancels is whether the supervisor says when a cancelled attempt
	// left its slot. One from before an agent update does not.
	answersCancels bool
	cancelled      cancelledAttempts
}

func newAttempts(slots int) *attempts {
	return &attempts{
		slots:     slots,
		active:    make(map[string]attemptPhase),
		cancelled: cancelledAttempts{at: make(map[string]time.Time)},
	}
}

// reconcile takes a supervisor's word for what its slots hold, but for the
// attempts sent to it that it may not have read yet. It returns the attempts
// the supervisor still runs though they were cancelled.
func (s *attempts) reconcile(ready *hostproto.SlotsReady, unread []string, now time.Time) (uncancelled []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting, s.answersCancels = int(ready.GetStartingSlots()), ready.StartingSlots != nil
	maps.DeleteFunc(s.active, func(_ string, phase attemptPhase) bool { return phase != attemptCompleting })
	for _, attempt := range slices.Concat(ready.GetRunningAttempts(), unread) {
		if _, completing := s.active[attempt]; completing {
			continue
		}
		s.active[attempt] = attemptRunning
		if s.cancelled.has(attempt, now) {
			s.awaitCancelLocked(attempt)
			uncancelled = append(uncancelled, attempt)
		}
	}
	return uncancelled
}

func (s *attempts) setStarting(slots int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting = slots
}

func (s *attempts) free() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slots - len(s.active) - s.starting
}

func (s *attempts) running() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var running []string
	for attempt, phase := range s.active {
		if phase != attemptCancelling {
			running = append(running, attempt)
		}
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
	s.active[attempt] = attemptRunning
	return true
}

func (s *attempts) cancel(attempt string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelled.add(attempt, now)
	if phase, active := s.active[attempt]; active && phase == attemptRunning {
		s.awaitCancelLocked(attempt)
	}
}

func (s *attempts) awaitCancelLocked(attempt string) {
	if s.answersCancels {
		s.active[attempt] = attemptCancelling
	} else {
		delete(s.active, attempt)
	}
}

func (s *attempts) finish(attempt string) (wanted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	phase, active := s.active[attempt]
	switch {
	case active && phase == attemptRunning:
		s.active[attempt] = attemptCompleting
		return true
	case phase == attemptCancelling:
		delete(s.active, attempt)
	}
	return false
}

func (s *attempts) done(attempt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, attempt)
}

func (s *attempts) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.active)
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
