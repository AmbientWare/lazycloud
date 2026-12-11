package edge

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/execution"
)

const (
	publishInterval = time.Second
	renewAfter      = execution.EndpointLoadTTL / 3
	// lineShare is how long one read of what the other edges published
	// serves every request for the release. The others publish once a
	// publishInterval, so a read this old is nearly as good as a new one,
	// and a flood at a full line costs PostgreSQL one read per lineShare
	// instead of one per request.
	lineShare = publishInterval / 5
)

type releaseLoad struct {
	release    uuid.UUID
	keepWarm   time.Duration
	inFlight   int
	waiting    int
	window     windowMax
	wake       bool
	published  execution.EndpointLoad
	renewedAt  time.Time
	checkedAt  time.Time
	everPushed bool
}

// otherEdges is the requests for one release waiting at the other edges, as
// last read.
type otherEdges struct {
	waiting int
	at      time.Time
	// reading is open while a read is in flight.
	reading chan struct{}
}

// lineFull reports whether the release's line is full by what waits here
// and a read of the other edges no older than lineShare. It costs no query,
// so it turns a request away before its body is read; acquire reads the
// other edges when a request has to wait.
func (e *Edge) lineFull(r *release) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	elsewhere := 0
	if o := e.others[r.id]; o != nil && time.Since(o.at) < lineShare {
		elsewhere = o.waiting
	}
	return e.lineFullLocked(r, elsewhere)
}

// waitingElsewhere returns the requests for release that wait at the other
// edges. Requests within lineShare of one read share it. A read that fails,
// or outlasts the request's deadline or the time the others take to publish
// again, counts as the last one: the line then admits by an older count
// rather than fail the request.
func (e *Edge) waitingElsewhere(ctx context.Context, release uuid.UUID, deadline time.Time) int {
	for {
		e.mu.Lock()
		o := e.others[release]
		if o == nil {
			o = &otherEdges{}
			putCapped(e.others, release, o, maxCachedReleases)
		}
		last, reading := o.waiting, o.reading
		if time.Since(o.at) < lineShare {
			e.mu.Unlock()
			return last
		}
		if reading == nil {
			reading = make(chan struct{})
			o.reading = reading
			e.mu.Unlock()
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(publishInterval, time.Until(deadline)))
			waiting, err := e.execution.WaitingAtOtherEdges(readCtx, e.id, release)
			cancel()
			if err != nil {
				e.logger.WarnContext(ctx, "read the other edges' waiting requests", "release_id", release, "error", err)
				waiting = last
			}
			e.mu.Lock()
			o.waiting, o.at, o.reading = waiting, time.Now(), nil
			e.mu.Unlock()
			close(reading)
			return waiting
		}
		e.mu.Unlock()
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-reading:
			timer.Stop()
		case <-timer.C:
			return last
		case <-ctx.Done():
			timer.Stop()
			return last
		}
	}
}

// lineFullLocked reports whether the release's line is full. The line is
// one across edges: the requests waiting here and elsewhere, those the
// other edges last published.
func (e *Edge) lineFullLocked(r *release, elsewhere int) bool {
	waiting := elsewhere
	if l := e.loads[r.id]; l != nil {
		waiting += l.waiting
	}
	return waiting >= r.maxPending
}

func (e *Edge) countLocked(r *release, count func(*releaseLoad)) *releaseLoad {
	l := e.loads[r.id]
	if l == nil {
		l = &releaseLoad{release: r.id, keepWarm: r.keepWarm}
		e.loads[r.id] = l
	}
	count(l)
	l.sampleLocked(time.Now())
	return l
}

func (l *releaseLoad) sampleLocked(now time.Time) {
	l.window.push(now, l.inFlight+l.waiting, l.keepWarm)
}

func (l *releaseLoad) untilFailureCheck(now time.Time, interval time.Duration) time.Duration {
	return max(interval-now.Sub(l.checkedAt), 0)
}

func (e *Edge) kick(release uuid.UUID) {
	e.mu.Lock()
	if l := e.loads[release]; l != nil {
		l.wake = true
	}
	e.mu.Unlock()
	select {
	case e.publish <- struct{}{}:
	default:
	}
}

func (e *Edge) publishLoads(ctx context.Context) {
	ticker := time.NewTicker(publishInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-e.publish:
		}
		loads, wake := e.collectLoads(time.Now())
		if len(loads) == 0 {
			continue
		}
		if err := e.execution.PublishEndpointLoads(ctx, e.id, loads, wake); err != nil {
			if ctx.Err() != nil {
				return
			}
			e.logger.WarnContext(ctx, "publish endpoint demand", "error", err)
			e.mu.Lock()
			for _, l := range e.loads {
				l.renewedAt = time.Time{}
				l.wake = l.wake || l.waiting > 0
			}
			e.mu.Unlock()
		}
	}
}

func (e *Edge) collectLoads(now time.Time) ([]execution.EndpointLoad, []uuid.UUID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var loads []execution.EndpointLoad
	var wake []uuid.UUID
	for id, l := range e.loads {
		current := execution.EndpointLoad{
			Release: id, InFlight: l.inFlight, Waiting: l.waiting,
			WindowPeak: l.window.max(now, l.inFlight+l.waiting, l.keepWarm),
		}
		idle := current.InFlight == 0 && current.Waiting == 0 && current.WindowPeak == 0
		if idle && (!l.everPushed || l.published == current) {
			delete(e.loads, id)
			continue
		}
		if current == l.published && now.Sub(l.renewedAt) < renewAfter && !l.wake {
			continue
		}
		loads = append(loads, current)
		if l.wake && current.Waiting > 0 {
			wake = append(wake, id)
		}
		l.wake = false
		l.published, l.renewedAt, l.everPushed = current, now, true
	}
	return loads, wake
}

type windowMax struct {
	at     []time.Time
	values []int
}

func (w *windowMax) push(now time.Time, value int, window time.Duration) {
	w.expire(now, window)
	for n := len(w.values); n > 0 && w.values[n-1] <= value; n = len(w.values) {
		w.at, w.values = w.at[:n-1], w.values[:n-1]
	}
	w.at, w.values = append(w.at, now), append(w.values, value)
}

func (w *windowMax) max(now time.Time, current int, window time.Duration) int {
	w.expire(now, window)
	if len(w.values) > 0 && w.values[0] > current {
		return w.values[0]
	}
	return current
}

func (w *windowMax) expire(now time.Time, window time.Duration) {
	start := now.Add(-window)
	heldAtStart := 0
	for heldAtStart+1 < len(w.at) && w.at[heldAtStart+1].Before(start) {
		heldAtStart++
	}
	w.at, w.values = w.at[heldAtStart:], w.values[heldAtStart:]
	if len(w.at) == 1 && w.at[0].Before(start) {
		w.at, w.values = w.at[:0], w.values[:0]
	}
}
