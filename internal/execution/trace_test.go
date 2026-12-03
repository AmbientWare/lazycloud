package execution

import (
	"context"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// A claimed task records its queue wait only in the trace it came with; a
// task without one, such as a cron task, starts no trace.
func TestClaimsRecordQueueWaitsOnlyInTheirTrace(t *testing.T) {
	t.Parallel()
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	ctx, call := provider.Tracer("").Start(context.Background(), "ClaimTasks")
	defer call.End()
	stored := "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	for _, parent := range []string{"", "not a traceparent", stored} {
		traceClaim(ctx, ClaimedTask{TraceParent: parent}, time.Now(), ContainerID{}, "")
	}
	ended := spans.Ended()
	if len(ended) != 1 || ended[0].Name() != "execution.queued" || ended[0].SpanContext().TraceID().String() != "0af7651916cd43dd8448eb211c80319c" {
		t.Fatalf("recorded %d queue waits, want one in the stored trace", len(ended))
	}
}

func TestClaimCarriesTheSubmittingTrace(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	l := listen(t, pool)
	f := deployedFunction(t, pool, `{"max_pending_tasks": 100}`)
	host, container := placedContainer(t, pool, f, ContainerReady, 2)
	claim := func() ClaimedTask {
		t.Helper()
		claimed, err := e.ClaimTasks(t.Context(), l, host, container, 1, 0)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim: %v %+v", err, claimed)
		}
		return claimed[0]
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1, 2, 3}, SpanID: trace.SpanID{4, 5, 6}, TraceFlags: trace.FlagsSampled,
	})
	if _, err := e.Submit(trace.ContextWithSpanContext(t.Context(), sc), SubmitRequest{
		Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: jsonInputs(1),
	}); err != nil {
		t.Fatal(err)
	}
	if traced, want := claim(), "00-"+sc.TraceID().String()+"-"+sc.SpanID().String()+"-01"; traced.TraceParent != want {
		t.Fatalf("traceparent %q, want %q", traced.TraceParent, want)
	}
	submit(t, e, f, 1)
	if untraced := claim(); untraced.TraceParent != "" {
		t.Fatalf("untraced submit carried %q", untraced.TraceParent)
	}
}
