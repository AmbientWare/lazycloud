package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const scope = "github.com/AmbientWare/lazycloud"

func tracerOf(ctx context.Context) trace.Tracer {
	return trace.SpanFromContext(ctx).TracerProvider().Tracer(scope)
}

// Start starts a child of ctx's span with ctx's tracer.
func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return tracerOf(ctx).Start(ctx, name, opts...) //nolint:spancheck // The caller ends it.
}

// StartIn starts a span with tracer as a child of the span traceparent
// names, or as a new root when traceparent is empty or malformed, never as
// a child of ctx's span.
func StartIn(ctx context.Context, tracer trace.Tracer, traceparent, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if sc := SpanContextOf(traceparent); sc.IsValid() {
		ctx = trace.ContextWithRemoteSpanContext(ctx, sc)
	} else {
		opts = append(opts, trace.WithNewRoot())
	}
	return tracer.Start(ctx, name, opts...) //nolint:spancheck // The caller ends it.
}

// StartFor is StartIn with the tracer of ctx's span, for a step of a pass
// or request on work that carries its own trace.
func StartFor(ctx context.Context, traceparent, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return StartIn(ctx, tracerOf(ctx), traceparent, name, opts...) //nolint:spancheck // The caller ends it.
}

// Step runs fn in a child span of ctx's named name, failed when fn fails.
func Step(ctx context.Context, name string, fn func(context.Context) error, attrs ...attribute.KeyValue) error {
	ctx, span := Start(ctx, name, trace.WithAttributes(attrs...))
	err := fn(ctx)
	Fail(span, err)
	return err
}

// Fail marks span failed with err, when err is not nil, and ends it. The
// exporter redacts the message.
func Fail(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// SpanContextOf is the remote span a W3C traceparent names; invalid when
// it is empty or malformed.
//
//nolint:contextcheck // Parsing a string needs no caller context.
func SpanContextOf(traceparent string) trace.SpanContext {
	return trace.SpanContextFromContext(WithTraceParent(context.Background(), traceparent))
}

// Attribute keys of span attributes beside the correlation keys.
const (
	AttrImage   = "lazycloud.image"
	AttrLayer   = "lazycloud.layer"
	AttrBuild   = "lazycloud.build_id"
	AttrRelease = "lazycloud.release_id"
)

// Container is the container_id attribute.
func Container(id string) attribute.KeyValue { return attribute.String("lazycloud."+KeyContainer, id) }

// Host is the host_id attribute.
func Host(id string) attribute.KeyValue { return attribute.String("lazycloud."+KeyHost, id) }

// Task is the task_id attribute.
func Task(id string) attribute.KeyValue { return attribute.String("lazycloud."+KeyTask, id) }
