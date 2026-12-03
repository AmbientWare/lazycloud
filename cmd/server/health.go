package main

import (
	"net/http"
	"sync/atomic"

	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

type health struct {
	draining atomic.Bool
}

func (h *health) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		telemetry.WriteProbe(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", h.readyUnlessDraining)
	return mux
}

func (h *health) readyUnlessDraining(w http.ResponseWriter, _ *http.Request) {
	if h.draining.Load() {
		telemetry.WriteProbe(w, http.StatusServiceUnavailable, "draining")
		return
	}
	telemetry.WriteProbe(w, http.StatusOK, "ok")
}
