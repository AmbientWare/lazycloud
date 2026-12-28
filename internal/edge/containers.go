package edge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/execution"
)

type workloadState struct {
	id               uuid.UUID
	loaded           bool
	started, applied uint64
	stale            bool
	containers       map[uuid.UUID]*slot
	changed          chan struct{}
	lines            map[lineKey][]*place
	servingLine      *time.Timer
}

// lineKey is what a request waits for: a release, by its own version or as
// the latest, or one container. Requests alike in it wait in one line.
type lineKey struct {
	release, container uuid.UUID
	latest             bool
}

// place is a waiting request's position. Numbers order the requests of a
// workload, and one a container turned away keeps its own.
type place struct {
	target target
	number uint64
	served chan struct{}
	lease  *lease
}

type slot struct {
	id          uuid.UUID
	release     uuid.UUID
	version     int
	host        uuid.UUID
	traceparent string
	inflight    int
	busyUntil   time.Time
}

const avoidFor = 200 * time.Millisecond

func (ws *workloadState) wake() {
	close(ws.changed)
	ws.changed = make(chan struct{})
}

func (e *Edge) stateLocked(workload uuid.UUID) *workloadState {
	ws := e.workloads[workload]
	if ws == nil {
		ws = &workloadState{id: workload, containers: map[uuid.UUID]*slot{}, changed: make(chan struct{}), lines: map[lineKey][]*place{}}
		e.workloads[workload] = ws
	}
	return ws
}

func (e *Edge) load(ctx context.Context, workload uuid.UUID) error {
	e.mu.Lock()
	ws := e.stateLocked(workload)
	ws.started++
	read := ws.started
	e.mu.Unlock()
	rows, err := e.execution.ReadyContainers(ctx, workload)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := e.release(ctx, row.Release); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.applyLocked(ws, read, rows)
	return nil
}

func (e *Edge) applyLocked(ws *workloadState, read uint64, rows []execution.ReadyContainer) {
	if read < ws.applied {
		return
	}
	ws.applied = read
	ws.stale = false
	next := make(map[uuid.UUID]*slot, len(rows))
	for _, row := range rows {
		id := uuid.UUID(row.Container)
		if old := ws.containers[id]; old != nil {
			next[id] = old
			continue
		}
		next[id] = &slot{id: id, release: row.Release, version: row.Version, host: row.Host, traceparent: row.Traceparent}
	}
	ws.containers = next
	ws.loaded = true
	e.serveLinesLocked(ws)
	ws.wake()
}

func (e *Edge) markChanged(workload uuid.UUID) {
	e.mu.Lock()
	ws, tracked := e.workloads[workload]
	e.mu.Unlock()
	if !tracked {
		return
	}
	select {
	case e.refresh <- workload:
	default:
		e.mu.Lock()
		ws.stale = true
		ws.wake()
		e.mu.Unlock()
	}
}

func (e *Edge) refreshAll() {
	e.mu.Lock()
	ids := make([]uuid.UUID, 0, len(e.workloads))
	for id := range e.workloads {
		ids = append(ids, id)
	}
	e.mu.Unlock()
	for _, id := range ids {
		e.markChanged(id)
	}
}

func (e *Edge) refreshContainers(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-e.refresh:
			if err := e.load(ctx, id); err != nil && ctx.Err() == nil {
				e.logger.WarnContext(ctx, "reload endpoint containers", "workload_id", id, "error", err)
			}
		}
	}
}

var (
	errNoCapacity  = errors.New("no container became ready in time")
	errTooManyWait = errors.New("too many requests are waiting for a container")
)

type releaseFailedError struct{ reason string }

func (e *releaseFailedError) Error() string { return e.reason }

type lease struct {
	e     *Edge
	ws    *workloadState
	slot  *slot
	load  *releaseLoad
	ended bool
	cold  bool
	place *place
}

func (e *Edge) acquire(ctx context.Context, t target, deadline time.Time, turnedAway *lease) (*lease, error) {
	e.mu.Lock()
	ws := e.stateLocked(t.workload.id)
	loaded := ws.loaded
	e.mu.Unlock()
	if !loaded {
		if err := e.load(ctx, t.workload.id); err != nil {
			return nil, err
		}
	}
	var load *releaseLoad
	var mine *place
	cold, countedElsewhere, elsewhere := false, false, 0
	defer func() {
		if mine != nil {
			e.mu.Lock()
			e.leaveLineLocked(ws, mine)
			e.mu.Unlock()
		}
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		e.mu.Lock()
		if ws.stale {
			e.mu.Unlock()
			if err := e.load(ctx, t.workload.id); err != nil {
				return nil, err
			}
			continue
		}
		if turnedAway != nil {
			if turnedAway.place != nil {
				mine = &place{target: t, number: turnedAway.place.number}
				load = e.joinLineLocked(ws, mine)
			}
			turnedAway.turnedAwayLocked()
			turnedAway = nil
		}
		e.serveLinesLocked(ws)
		s, any := e.pickLocked(ws, t, time.Now())
		if mine == nil && s != nil {
			l := e.takeLocked(ws, s, t)
			e.mu.Unlock()
			l.cold = cold
			return l, nil
		}
		if mine != nil && mine.lease != nil {
			l := mine.lease
			mine = nil
			e.mu.Unlock()
			l.cold = cold
			return l, nil
		}
		if mine == nil {
			if !countedElsewhere {
				e.mu.Unlock()
				elsewhere, countedElsewhere = e.waitingElsewhere(ctx, t.release.id, deadline), true
				continue
			}
			if e.lineFullLocked(t.release, elsewhere) {
				e.mu.Unlock()
				return nil, errTooManyWait
			}
			e.places++
			mine = &place{target: t, number: e.places}
			load = e.joinLineLocked(ws, mine)
			e.serveLinesLocked(ws)
		}
		cold = cold || !any
		check := false
		var recheck <-chan time.Time
		if !any {
			now := time.Now()
			if wait := load.untilFailureCheck(now, e.failureCheck); wait > 0 {
				recheck = time.After(wait)
			} else {
				load.checkedAt = now
				check = true
			}
		}
		changed := ws.changed
		e.mu.Unlock()
		if !any {
			e.kick(t.release.id)
		}
		if check {
			if err := e.checkFailure(ctx, t); err != nil {
				return nil, err
			}
		}
		select {
		case <-mine.served:
		case <-changed:
		case <-recheck:
		case <-timer.C:
			return nil, errNoCapacity
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for a container: %w", ctx.Err())
		}
	}
}

func (t target) line() lineKey {
	key := lineKey{release: t.release.id, latest: t.latest}
	if t.container != nil {
		key.container = *t.container
	}
	return key
}

func (e *Edge) joinLineLocked(ws *workloadState, p *place) *releaseLoad {
	p.served = make(chan struct{})
	key := p.target.line()
	at, _ := slices.BinarySearchFunc(ws.lines[key], p, func(a, b *place) int { return cmp.Compare(a.number, b.number) })
	ws.lines[key] = slices.Insert(ws.lines[key], at, p)
	return e.countLocked(p.target.release, func(l *releaseLoad) { l.waiting++ })
}

// leaveLineLocked gives back the slot p was served, or its place in line.
func (e *Edge) leaveLineLocked(ws *workloadState, p *place) {
	if p.lease != nil {
		p.lease.endLocked()
		return
	}
	e.dropPlaceLocked(ws, p)
}

func (e *Edge) dropPlaceLocked(ws *workloadState, p *place) {
	key := p.target.line()
	line := slices.DeleteFunc(ws.lines[key], func(other *place) bool { return other == p })
	if ws.lines[key] = line; len(line) == 0 {
		delete(ws.lines, key)
	}
	e.countLocked(p.target.release, func(l *releaseLoad) { l.waiting-- })
}

func (e *Edge) takeLocked(ws *workloadState, s *slot, t target) *lease {
	s.inflight++
	load := e.countLocked(t.release, func(l *releaseLoad) { l.inFlight++ })
	return &lease{e: e, ws: ws, slot: s, load: load}
}

// serveLinesLocked gives every free slot to the longest waiting request it
// can serve, so after it a free slot is one no waiting request can take. It
// wakes only the requests it serves, and runs again when a container that
// turned a request away is offered requests again.
func (e *Edge) serveLinesLocked(ws *workloadState) {
	now := time.Now()
	for {
		var first *place
		var free *slot
		for _, line := range ws.lines {
			if first != nil && line[0].number > first.number {
				continue
			}
			if s, _ := e.pickLocked(ws, line[0].target, now); s != nil {
				first, free = line[0], s
			}
		}
		if first == nil {
			break
		}
		e.dropPlaceLocked(ws, first)
		first.lease = e.takeLocked(ws, free, first.target)
		first.lease.place = first
		close(first.served)
	}
	if until := avoidedUntilLocked(ws, now); len(ws.lines) > 0 && !until.IsZero() && ws.servingLine == nil {
		ws.servingLine = time.AfterFunc(time.Until(until), func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			ws.servingLine = nil
			e.serveLinesLocked(ws)
		})
	}
}

func (e *Edge) pickLocked(ws *workloadState, t target, now time.Time) (*slot, bool) {
	candidates := func(match func(*slot) bool) (*slot, bool) {
		var best *slot
		var bestFree int
		found := false
		for _, s := range ws.containers {
			if !match(s) {
				continue
			}
			found = true
			if now.Before(s.busyUntil) {
				continue
			}
			free := e.capacityLocked(s) - s.inflight
			if free > 0 && (best == nil || free > bestFree) {
				best, bestFree = s, free
			}
		}
		return best, found
	}
	if t.container != nil {
		return candidates(func(s *slot) bool { return s.id == *t.container })
	}
	if best, found := candidates(func(s *slot) bool { return s.release == t.release.id }); found || !t.latest {
		return best, found
	}
	predecessor, ok := servingPredecessorLocked(ws, t.release.version)
	if !ok {
		return nil, false
	}
	return candidates(func(s *slot) bool { return s.version == predecessor })
}

func servingPredecessorLocked(ws *workloadState, active *int) (int, bool) {
	if active == nil {
		return 0, false
	}
	newestOlder := 0
	for _, s := range ws.containers {
		if s.version > newestOlder && s.version < *active {
			newestOlder = s.version
		}
	}
	return newestOlder, newestOlder > 0
}

// avoidedUntilLocked is when the next container that turned a request away
// is offered requests again.
func avoidedUntilLocked(ws *workloadState, now time.Time) time.Time {
	var until time.Time
	for _, s := range ws.containers {
		if s.busyUntil.After(now) && (until.IsZero() || s.busyUntil.Before(until)) {
			until = s.busyUntil
		}
	}
	return until
}

func (e *Edge) capacityLocked(s *slot) int {
	if r := e.releases[s.release]; r != nil {
		return r.capacity
	}
	return 1
}

func (l *lease) end() {
	l.e.mu.Lock()
	defer l.e.mu.Unlock()
	l.endLocked()
}

func (l *lease) endLocked() { l.returnSeatLocked(time.Time{}) }

func (l *lease) turnedAway() {
	l.e.mu.Lock()
	defer l.e.mu.Unlock()
	l.turnedAwayLocked()
}

func (l *lease) turnedAwayLocked() { l.returnSeatLocked(time.Now().Add(avoidFor)) }

func (l *lease) returnSeatLocked(busyUntil time.Time) {
	if l.ended {
		return
	}
	l.ended = true
	l.slot.inflight--
	l.slot.busyUntil = busyUntil
	l.load.inFlight--
	l.load.sampleLocked(time.Now())
	l.e.serveLinesLocked(l.ws)
}

func (e *Edge) checkFailure(ctx context.Context, t target) error {
	if err := e.execution.AdmitCold(ctx, uuid.UUID(t.workload.workspace), t.release.spec); err != nil {
		return err
	}
	held, err := e.execution.RetryStart(ctx, t.release.id)
	switch {
	case err != nil:
		return err
	case held == nil:
		return nil
	case held.Kind == execution.FailureLoadError:
		return &releaseFailedError{reason: "the handler failed to load: " + held.Message}
	}
	return &releaseFailedError{reason: "the container failed to start: " + held.Message}
}
