package edge

import (
	"context"
	"errors"
	"fmt"
	"sync"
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
}

type slot struct {
	id          uuid.UUID
	release     uuid.UUID
	version     int
	host        uuid.UUID
	traceparent string
	inflight    int
	avoid       time.Time
}

const avoidFor = 200 * time.Millisecond

func (ws *workloadState) wake() {
	close(ws.changed)
	ws.changed = make(chan struct{})
}

func (e *Edge) stateLocked(workload uuid.UUID) *workloadState {
	ws := e.workloads[workload]
	if ws == nil {
		ws = &workloadState{id: workload, containers: map[uuid.UUID]*slot{}, changed: make(chan struct{})}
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

// lease is one request slot of a container, counted taken by the lead edge
// until it ends.
type lease struct {
	container, host uuid.UUID
	traceparent     string
	cold            bool
	once            sync.Once
	done            func(refused, gone bool)
}

func (l *lease) end() { l.once.Do(func() { l.done(false, false) }) }

// refused ends the lease of a request the container turned away; gone says
// the container does not run on its host.
func (l *lease) refused(gone bool) { l.once.Do(func() { l.done(true, gone) }) }

// acquire waits until deadline for a slot of a container that serves t.
// The lead edge keeps every release's line and its containers' counts, so
// both hold across edges; any other edge takes the slot from it.
func (e *Edge) acquire(ctx context.Context, t target, deadline time.Time) (*lease, error) {
	for {
		lead, err := e.lead(ctx)
		if err != nil {
			return nil, err
		}
		if lead.id == e.id {
			return e.acquireHere(ctx, t, deadline)
		}
		l, err := e.leaseFrom(ctx, lead, t, deadline)
		switch {
		case errors.Is(err, errLeadSilent):
			err = e.takeLead(ctx, lead.id)
		case errors.Is(err, errNotLead):
			_, err = e.readLead(ctx)
		default:
			return l, err
		}
		if err != nil {
			return nil, err
		}
	}
}

func (e *Edge) acquireHere(ctx context.Context, t target, deadline time.Time) (*lease, error) {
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
	waiting, cold := false, false
	defer func() {
		if waiting {
			e.mu.Lock()
			load.waiting--
			load.sampleLocked(time.Now())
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
		s, any := e.pickLocked(ws, t)
		if s != nil {
			s.inflight++
			if waiting {
				load.waiting--
				waiting = false
			}
			load = e.countLocked(t.release, func(l *releaseLoad) { l.inFlight++ })
			e.mu.Unlock()
			return &lease{container: s.id, host: s.host, traceparent: s.traceparent, cold: cold, done: func(refused, gone bool) {
				e.endLease(ws, s, load, refused, gone)
			}}, nil
		}
		if !waiting {
			if e.overPendingLocked(t.release) {
				e.mu.Unlock()
				return nil, errTooManyWait
			}
			load = e.countLocked(t.release, func(l *releaseLoad) { l.waiting++ })
			waiting = true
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
		var avoided <-chan time.Time
		if until := avoidedUntilLocked(ws); !until.IsZero() {
			avoided = time.After(time.Until(until))
		}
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
		case <-changed:
		case <-avoided:
		case <-recheck:
		case <-timer.C:
			return nil, errNoCapacity
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for a container: %w", ctx.Err())
		}
	}
}

func (e *Edge) pickLocked(ws *workloadState, t target) (*slot, bool) {
	now := time.Now()
	candidates := func(match func(*slot) bool) (*slot, bool) {
		var best *slot
		var bestFree int
		found := false
		for _, s := range ws.containers {
			if !match(s) {
				continue
			}
			found = true
			if now.Before(s.avoid) {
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

func avoidedUntilLocked(ws *workloadState) time.Time {
	now := time.Now()
	var until time.Time
	for _, s := range ws.containers {
		if s.avoid.After(now) && s.avoid.After(until) {
			until = s.avoid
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

func (e *Edge) endLease(ws *workloadState, s *slot, load *releaseLoad, refused, gone bool) {
	e.mu.Lock()
	if refused {
		s.avoid = time.Now().Add(avoidFor)
	}
	s.inflight--
	load.inFlight--
	load.sampleLocked(time.Now())
	ws.wake()
	e.mu.Unlock()
	if gone {
		e.markChanged(ws.id)
	}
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
