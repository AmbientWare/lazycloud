package hostsession

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

type pendingStart struct {
	span     trace.Span
	assigned *time.Time
	wait     trace.Span
	linked   map[string]bool
}

func (sess *session) startContext(ctx context.Context, start execution.StartCommand) context.Context {
	p, ok := sess.starts[start.Container]
	if !ok {
		_, span := telemetry.StartIn(ctx, sess.server.tracer, start.Traceparent, "hostsession.start", trace.WithAttributes(
			telemetry.Container(start.Container.String()), telemetry.Host(sess.host.String())))
		p = &pendingStart{span: span, assigned: start.AssignedAt, linked: map[string]bool{}}
		sess.starts[start.Container] = p
	}
	return trace.ContextWithSpan(ctx, p.span)
}

func (sess *session) waiting(ctx context.Context, container execution.ContainerID, kind, traceparent string) {
	p := sess.starts[container]
	if p.wait == nil {
		_, p.wait = sess.server.tracer.Start(ctx, "hostsession.image_wait", trace.WithAttributes(attribute.String("lazycloud.wait", kind)))
	}
	work := telemetry.SpanContextOf(traceparent)
	if work.IsValid() && !p.linked[traceparent] && work.TraceID() != p.span.SpanContext().TraceID() {
		p.linked[traceparent] = true
		p.wait.AddLink(trace.Link{SpanContext: work})
	}
}

type startEnd int

const (
	startDropped startEnd = iota
	startDone
	startPaused
)

func (sess *session) endStart(ctx context.Context, container execution.ContainerID, failure string, end startEnd) {
	p := sess.starts[container]
	if p == nil {
		return
	}
	delete(sess.starts, container)
	if end != startDropped {
		sess.recordConversionStage(ctx, container, p, end)
	}
	if p.wait != nil {
		p.wait.End()
	}
	if failure != "" {
		p.span.SetStatus(codes.Error, failure)
	}
	p.span.End()
}

func (sess *session) endStarts(ctx context.Context, derived map[execution.ContainerID]bool) {
	end := startDropped
	if derived == nil {
		end = startPaused
	}
	for container := range sess.starts {
		if !derived[container] {
			sess.endStart(ctx, container, "", end)
		}
	}
}

func (sess *session) recordConversionStage(ctx context.Context, container execution.ContainerID, p *pendingStart, end startEnd) {
	obs := sess.server.config.Observability
	if obs == nil || p.assigned == nil {
		return
	}
	waitedInThisSession := p.wait != nil
	sentAfterEarlierSessionWaited := end == startDone && p.assigned.Before(sess.opened)
	var err error
	switch {
	case waitedInThisSession:
		stage := observability.StartupStage{Kind: observability.StageConversion, StartedAt: *p.assigned, FinishedAt: time.Now()}
		err = obs.RecordStartup(ctx, sess.host, container, []observability.StartupStage{stage})
	case sentAfterEarlierSessionWaited:
		err = obs.ExtendConversion(ctx, sess.host, container, time.Now())
	}
	if err != nil {
		sess.server.logger.WarnContext(ctx, "recording the conversion stage failed", "container_id", container.String(), "error", err)
	}
}
