package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	stallAllowance = 2 * time.Minute
	passTimeout    = time.Minute
)

type heartbeats struct {
	passTimeout time.Duration
	leading     func() bool

	mu    sync.Mutex
	loops map[string]*heartbeat
}

type heartbeat struct {
	limit    time.Duration
	since    time.Time
	finished bool
}

func newHeartbeats(leading func() bool) *heartbeats {
	return &heartbeats{passTimeout: passTimeout, leading: leading, loops: map[string]*heartbeat{}}
}

type progressKey struct{}

func (h *heartbeats) track(name string, interval time.Duration, pass func(context.Context) bool) func(context.Context) bool {
	h.mu.Lock()
	h.loops[name] = &heartbeat{limit: interval + stallAllowance, since: time.Now()}
	h.mu.Unlock()
	return func(ctx context.Context) bool {
		ctx, cancel := context.WithTimeout(ctx, h.passTimeout)
		defer cancel()
		skipped := pass(context.WithValue(ctx, progressKey{}, func() { h.beat(name, false) }))
		h.beat(name, true)
		return skipped
	}
}

func (h *heartbeats) beat(name string, finished bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	beat := h.loops[name]
	beat.since = time.Now()
	beat.finished = beat.finished || finished
}

func (h *heartbeats) rebase(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, beat := range h.loops {
		beat.since = now
	}
}

func progressed(ctx context.Context) {
	if beat, ok := ctx.Value(progressKey{}).(func()); ok {
		beat()
	}
}

func (h *heartbeats) check(now time.Time) (starting, stalled []string) {
	leading := h.leading()
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, beat := range h.loops {
		if leading && now.Sub(beat.since) > beat.limit {
			stalled = append(stalled, name)
		} else if !beat.finished {
			starting = append(starting, name)
		}
	}
	slices.Sort(starting)
	slices.Sort(stalled)
	return starting, stalled
}

func (h *heartbeats) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if _, stalled := h.check(time.Now()); len(stalled) > 0 {
			telemetry.WriteProbe(w, http.StatusServiceUnavailable, "stalled: "+strings.Join(stalled, ", "))
			return
		}
		telemetry.WriteProbe(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		starting, stalled := h.check(time.Now())
		switch {
		case len(stalled) > 0:
			telemetry.WriteProbe(w, http.StatusServiceUnavailable, "stalled: "+strings.Join(stalled, ", "))
		case len(starting) > 0:
			telemetry.WriteProbe(w, http.StatusServiceUnavailable, "starting: "+strings.Join(starting, ", "))
		default:
			telemetry.WriteProbe(w, http.StatusOK, "ok")
		}
	})
	return mux
}
