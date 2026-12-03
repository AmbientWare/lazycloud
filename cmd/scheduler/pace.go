package main

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

type pace struct {
	ticks   ticks
	mu      sync.Mutex
	leading bool
	live    bool
	changed chan struct{}
}

func newPace(t ticks) *pace {
	return &pace{ticks: t, live: true, changed: make(chan struct{})}
}

func (p *pace) state() (leading, live bool, changed <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.leading, p.live, p.changed
}

func (p *pace) set(update func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	leading, live := p.leading, p.live
	update()
	if leading != p.leading || live != p.live {
		close(p.changed)
		p.changed = make(chan struct{})
	}
}

func (p *pace) setLive(live bool) { p.set(func() { p.live = live }) }

func (p *pace) lead(ctx context.Context, leading bool, probe func(context.Context) (bool, error), logger *slog.Logger) {
	if !leading {
		p.set(func() { p.leading = false })
		return
	}
	live := probeLive(ctx, probe, logger)
	p.set(func() { p.leading, p.live = true, live })
}

func probeLive(ctx context.Context, probe func(context.Context) (bool, error), logger *slog.Logger) bool {
	live, err := probe(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.ErrorContext(ctx, "live work probe", "error", err)
		}
		const failedProbeCountsAsLive = true
		return failedProbeCountsAsLive
	}
	return live
}

func (p *pace) isLeading() bool {
	leading, _, _ := p.state()
	return leading
}

func (p *pace) watch(ctx context.Context, probe func(context.Context) (bool, error), wake <-chan struct{}, logger *slog.Logger) error {
	for {
		if leading, _, _ := p.state(); leading {
			p.setLive(probeLive(ctx, probe, logger))
		}
		leading, live, changed := p.state()
		wait := p.ticks.safety
		if live {
			wait = p.ticks.tick
		}
		if !sleep(ctx, wait, leading, wake, changed, nil) {
			return nil
		}
	}
}

func sleep(ctx context.Context, d time.Duration, timed bool, a, b, c <-chan struct{}) bool {
	var fire <-chan time.Time
	if timed {
		timer := time.NewTimer(d)
		defer timer.Stop()
		fire = timer.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-fire:
	case <-a:
	case <-b:
	case <-c:
	}
	return true
}

type cadence struct {
	every time.Duration
	quiet bool
	due   func(context.Context) (time.Time, bool, error)
	rerun func() (time.Time, bool)
}

func (p *pace) loop(ctx context.Context, c cadence, wake, alsoWake <-chan struct{}, pass func(context.Context) bool) error {
	for {
		again := pass(ctx)
		_, _, changedSincePass := p.state()
		wait, timed := p.wait(ctx, c, again)
		if !sleep(ctx, wait, timed, wake, alsoWake, changedSincePass) {
			return nil
		}
	}
}

func (p *pace) wait(ctx context.Context, c cadence, again bool) (time.Duration, bool) {
	if again {
		return p.ticks.contendedRetry, true
	}
	wait, timed := p.cadenceWait(ctx, c)
	if c.rerun == nil {
		return wait, timed
	}
	if at, ok := c.rerun(); ok && (!timed || time.Until(at) < wait) {
		return max(time.Until(at), 0), true
	}
	return wait, timed
}

func (p *pace) cadenceWait(ctx context.Context, c cadence) (time.Duration, bool) {
	leading, live, _ := p.state()
	switch {
	case !leading:
		return 0, false
	case !c.quiet || live:
		return c.every, true
	case c.due != nil:
		at, ok, err := c.due(ctx)
		if err != nil {
			return c.every, true
		}
		if ok {
			return min(max(time.Until(at), 0), p.ticks.safety), true
		}
	}
	return p.ticks.safety, true
}
