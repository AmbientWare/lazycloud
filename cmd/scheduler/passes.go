package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

func newPassTimer(tel *telemetry.Telemetry) func(name string, pass func(context.Context) bool) func(context.Context) bool {
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "lazycloud_scheduler_pass_seconds",
		Help:    "Duration of one scheduler pass by loop.",
		Buckets: prometheus.ExponentialBuckets(0.0002, 3, 12),
	}, []string{"pass"})
	contended := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "lazycloud_scheduler_pass_reruns_total",
		Help: "Passes that found their lock held or work left and ran again at once.",
	}, []string{"pass"})
	tel.Registry.MustRegister(duration, contended)
	tracer := tel.Tracer()
	return func(name string, pass func(context.Context) bool) func(context.Context) bool {
		observe := duration.WithLabelValues(name)
		rerun := contended.WithLabelValues(name)
		return func(ctx context.Context) bool {
			ctx, span := tracer.Start(ctx, telemetry.PassPrefix+name)
			began := time.Now()
			again := pass(ctx)
			observe.Observe(time.Since(began).Seconds())
			span.End()
			if again {
				rerun.Inc()
			}
			return again
		}
	}
}

type watch int

const (
	unwatched watch = iota
	timedOnly
	tracked
)

type loop struct {
	name       string
	cadence    cadence
	wake, also <-chan struct{}
	watch      watch
	pass       func(context.Context) bool
}

type step struct {
	what string
	warn bool
	do   func(context.Context, *slog.Logger) error
}

func steps(logger *slog.Logger, all ...step) func(context.Context) bool {
	return func(ctx context.Context) bool {
		for _, s := range all {
			err := s.do(ctx, logger)
			switch {
			case err == nil, ctx.Err() != nil:
			case s.warn:
				logger.WarnContext(ctx, s.what, "error", err)
			default:
				logger.ErrorContext(ctx, s.what, "error", err)
			}
		}
		return false
	}
}

func discardNoLogger[T any](do func(context.Context) (T, error)) func(context.Context, *slog.Logger) error {
	return func(ctx context.Context, _ *slog.Logger) error {
		_, err := do(ctx)
		return err
	}
}

func discard[T any](do func(context.Context, *slog.Logger) (T, error)) func(context.Context, *slog.Logger) error {
	return func(ctx context.Context, logger *slog.Logger) error {
		_, err := do(ctx, logger)
		return err
	}
}

func rerunning(l loop, logger *slog.Logger, what string, do func(context.Context, *slog.Logger) (skipped bool, again *time.Time, err error)) loop {
	var again *time.Time
	l.cadence.rerun = func() *time.Time { return again }
	l.pass = func(ctx context.Context) bool {
		skipped, at, err := do(ctx, logger)
		if err != nil && ctx.Err() == nil {
			logger.ErrorContext(ctx, what, "error", err)
		}
		again = at
		return skipped
	}
	return l
}

func after(wait time.Duration) *time.Time {
	if wait <= 0 {
		return nil
	}
	return new(time.Now().Add(wait))
}

func ledByLeader(l loop, leading func() bool, logger *slog.Logger, what string, do func(context.Context, *slog.Logger) (*time.Time, error)) loop {
	return rerunning(l, logger, what, func(ctx context.Context, logger *slog.Logger) (bool, *time.Time, error) {
		if !leading() {
			return false, nil, nil
		}
		at, err := do(ctx, logger)
		return false, at, err
	})
}
