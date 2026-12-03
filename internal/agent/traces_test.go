package agent

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestContainerAPICallsRunUnderTheirAttempt(t *testing.T) {
	t.Parallel()
	_, span := sdktrace.NewTracerProvider().Tracer("").Start(context.Background(), "attempt")
	defer span.End()
	c := &container{traces: map[string]attemptTrace{"attempt-1": {task: "task-1", span: span}}}
	head := func(task string) *hostproto.APIRequestHead {
		return &hostproto.APIRequestHead{Headers: []*hostproto.Header{{Name: "lazycloud-task", Value: task}}}
	}
	if got := trace.SpanContextFromContext(c.taskContext(t.Context(), taskOf(head("task-1")))); !got.Equal(span.SpanContext()) {
		t.Fatalf("the call of task-1 runs under %v, want the attempt's %v", got, span.SpanContext())
	}
	if got := trace.SpanContextFromContext(c.taskContext(t.Context(), taskOf(head("task-2")))); got.IsValid() {
		t.Fatalf("the call of another task runs under %v", got)
	}
}

func TestHostSpansReachTheSession(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(testkit.ShortDir(t), "t.sock")
	ctx, cancel := context.WithCancel(t.Context())
	out := &sessionOut{ch: make(chan *hostproto.HostMessage, 8), cancel: func() {}}
	a := &Agent{cfg: Config{TraceSocket: socket}, log: slog.New(slog.DiscardHandler), session: out}
	served := make(chan struct{})
	go func() {
		defer close(served)
		a.serveTraces(ctx)
	}()
	t.Cleanup(func() { cancel(); <-served })

	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	request := &collector.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
		Spans: []*tracepb.Span{{TraceId: make([]byte, 16), SpanId: make([]byte, 8), Name: "agent.start"}},
	}}}}}
	testkit.Eventually(t, "the trace endpoint takes the batch", func() bool {
		_, err := collector.NewTraceServiceClient(conn).Export(t.Context(), request)
		return err == nil
	})
	var got collector.ExportTraceServiceRequest
	if err := proto.Unmarshal((<-out.ch).GetTraces().GetOtlp(), &got); err != nil || !proto.Equal(&got, request) {
		t.Fatalf("the session carried %v (%v), want the exported batch", &got, err)
	}
}
