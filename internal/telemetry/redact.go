package telemetry

import (
	"context"
	"errors"
	"net/url"
	"regexp"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

type redacting struct{ sdktrace.SpanExporter }

func (r redacting) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for n, s := range spans {
		out[n] = redactedSpan{s}
	}
	return r.SpanExporter.ExportSpans(ctx, out) //nolint:wrapcheck // The exporter's error.
}

type redactedSpan struct{ sdktrace.ReadOnlySpan }

func (s redactedSpan) Attributes() []attribute.KeyValue {
	return redactAttrs(s.ReadOnlySpan.Attributes())
}

func (s redactedSpan) Status() sdktrace.Status {
	status := s.ReadOnlySpan.Status()
	status.Description = redact(status.Description)
	return status
}

func (s redactedSpan) Events() []sdktrace.Event {
	events := s.ReadOnlySpan.Events()
	out := make([]sdktrace.Event, len(events))
	for n, e := range events {
		e.Attributes = redactAttrs(e.Attributes)
		out[n] = e
	}
	return out
}

func redactAttrs(attrs []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, len(attrs))
	for n, a := range attrs {
		switch {
		case a.Key == semconv.URLQueryKey:
			a.Value = attribute.StringValue(redactedQuery)
		case a.Value.Type() == attribute.STRING:
			a.Value = attribute.StringValue(redact(a.Value.AsString()))
		}
		out[n] = a
	}
	return out
}

const redactedQuery = "<redacted>"

var urlQuery = regexp.MustCompile(`(https?://[^\s?"]*)\?[^\s"]*`)

// redact removes the query of every URL in message: an S3 presigned URL
// carries its signature there.
func redact(message string) string {
	return urlQuery.ReplaceAllString(message, "$1?"+redactedQuery)
}

// RedactURL is err with the query of the URL it names removed when it is a
// *url.Error, as a failed request to a presigned URL returns.
func RedactURL(err error) error {
	var failed *url.Error
	if !errors.As(err, &failed) {
		return err
	}
	stripped := redact(failed.URL)
	if u, parseErr := url.Parse(failed.URL); parseErr == nil {
		u.RawQuery, u.Fragment = "", ""
		stripped = u.String()
	}
	return &url.Error{Op: failed.Op, URL: stripped, Err: failed.Err}
}
