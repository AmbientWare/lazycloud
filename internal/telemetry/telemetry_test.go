package telemetry_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// Records logged with a context carry its correlation fields and the
// active trace, whichever binary logs them.
func TestLogsCarryCorrelationFieldsAndTrace(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	logger := telemetry.NewLogger(&out, telemetry.LogJSON, "agent")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{9}, SpanID: trace.SpanID{8}, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(t.Context(), sc)
	ctx = telemetry.With(ctx, slog.String(telemetry.KeyTask, "t1"), slog.String(telemetry.KeyContainer, "c1"))
	ctx = telemetry.With(ctx, slog.String(telemetry.KeyTask, "t2"))
	logger.InfoContext(ctx, "attempt finished", "attempt_id", "a1")
	var record map[string]any
	if err := json.Unmarshal(out.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"service": "agent", "task_id": "t2", "container_id": "c1", "attempt_id": "a1",
		"trace_id": sc.TraceID().String(), "span_id": sc.SpanID().String(),
	} {
		if record[key] != want {
			t.Fatalf("%s = %v, want %s in %s", key, record[key], want, out.String())
		}
	}
}

const presigned = "https://bucket.s3.amazonaws.com/layers/data?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=deadbeef"

type requests struct {
	collector.UnimplementedTraceServiceServer
	got chan *collector.ExportTraceServiceRequest
}

func (r *requests) Export(_ context.Context, req *collector.ExportTraceServiceRequest) (*collector.ExportTraceServiceResponse, error) {
	r.got <- req
	return &collector.ExportTraceServiceResponse{}, nil
}

func (r *requests) spans() []*tracepb.Span {
	var out []*tracepb.Span
	for len(r.got) > 0 {
		for _, rs := range (<-r.got).GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				out = append(out, ss.GetSpans()...)
			}
		}
	}
	return out
}

func serveCollector(t *testing.T, buffer int) (string, *requests) {
	t.Helper()
	lis := testkit.Listen(t)
	recv := &requests{got: make(chan *collector.ExportTraceServiceRequest, buffer)}
	g := grpc.NewServer()
	collector.RegisterTraceServiceServer(g, recv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	return lis.Addr().String(), recv
}

func TestRequestsExportSpansAndMetrics(t *testing.T) {
	t.Parallel()
	addr, recv := serveCollector(t, 16)
	tel, err := telemetry.New(t.Context(), telemetry.Config{Service: "server", OTLPEndpoint: addr, OTLPInsecure: true, SampleRatio: 1})
	if err != nil {
		t.Fatal(err)
	}
	handler := tel.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		telemetry.SetRoute(r.Context(), "tasks")
		w.WriteHeader(http.StatusTeapot)
	}), slog.New(slog.DiscardHandler))
	server := httptest.NewServer(handler)
	defer server.Close()
	traceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	for _, call := range []struct{ method, path string }{
		{"POST", "/v1/workspaces/acme/tasks?code=one-time-code"}, {"GET", "/v1/workspaces/acme/tasks/x"}, {"POST", "/v1/workspaces/acme/tasks/wait"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), call.method, server.URL+call.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTeapot || resp.Header.Get(telemetry.RequestIDHeader) == "" {
			t.Fatalf("response %d, request id %q", resp.StatusCode, resp.Header.Get(telemetry.RequestIDHeader))
		}
	}
	if err := tel.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	spans := recv.spans()
	if len(spans) != 1 || spans[0].GetName() != "tasks" || hex.EncodeToString(spans[0].GetTraceId()) == traceID ||
		len(spans[0].GetLinks()) != 1 || hex.EncodeToString(spans[0].GetLinks()[0].GetTraceId()) != traceID {
		t.Fatalf("exported spans %v", spans)
	}
	if exported := spans[0].String(); strings.Contains(exported, "one-time-code") {
		t.Fatalf("the exported span holds the request's query: %s", exported)
	}

	families, err := tel.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	counted := false
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			counted = counted || labels["operation"] == "tasks" && labels["status"] == "418" && metric.GetHistogram().GetSampleCount() == 3
		}
	}
	if !counted {
		t.Fatalf("metrics lack the three requests by operation and status:\n%v", families)
	}
}

func TestARequestAnsweredPastItsWaitOrLeftIsLoggedByOperationAndRayWithoutItsPath(t *testing.T) {
	t.Parallel()
	tel, err := telemetry.New(t.Context(), telemetry.Config{Service: "server"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	synctest.Test(t, func(t *testing.T) {
		ctx, leave := context.WithCancel(t.Context())
		handler := tel.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			operation, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
			telemetry.SetRoute(r.Context(), operation)
			switch operation {
			case "waits":
				telemetry.SetWait(r.Context(), time.Minute)
				<-time.After(time.Minute)
			case "overruns":
				telemetry.SetWait(r.Context(), time.Minute)
				<-time.After(time.Minute + telemetry.SlowRequest)
			case "leaves its wait":
				telemetry.SetWait(r.Context(), time.Minute)
				leave()
			case "abandoned":
				leave()
			}
			w.WriteHeader(http.StatusTeapot)
		}), telemetry.NewLogger(&out, telemetry.LogJSON, "server"))
		for _, operation := range []string{"answers", "waits", "overruns", "leaves its wait", "abandoned"} {
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/"+url.PathEscape(operation)+"/secret-id?token=secret", nil)
			req.Header.Set("Cf-Ray", "ray-"+operation)
			req.Header.Set("Authorization", "Bearer secret")
			handler.ServeHTTP(httptest.NewRecorder(), req)
		}
	})
	logged := out.String()
	overran, abandoned, _ := strings.Cut(strings.TrimSpace(logged), "\n")
	if !strings.Contains(overran, `"operation":"overruns"`) {
		t.Fatalf("the request answered past its wait is not logged first: %s", logged)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(abandoned), &record); err != nil {
		t.Fatalf("want exactly two records, got %s: %v", logged, err)
	}
	if record["level"] != "WARN" || record["operation"] != "abandoned" || record["caller_left"] != true ||
		record["method"] != http.MethodGet || record["cf_ray"] != "ray-abandoned" || record["request_id"] == nil {
		t.Fatalf("the abandoned request is logged as %s", logged)
	}
	if strings.Contains(logged, "secret") {
		t.Fatalf("the log carries the request's path, query or credentials: %s", logged)
	}
}

// A step started from a stored traceparent is a child in that trace. A
// gRPC call outside any traced step, a scheduler pass and a workload
// request past the edge's ratio start no trace, while a pass's step for a
// traced container records in that container's trace.
func TestStoredTraceparentsJoinTheirTrace(t *testing.T) {
	t.Parallel()
	addr, recv := serveCollector(t, 16)
	tel, err := telemetry.New(t.Context(), telemetry.Config{Service: "server", OTLPEndpoint: addr, OTLPInsecure: true, SampleRatio: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, root := tel.Tracer().Start(t.Context(), "submit")
	stored := telemetry.TraceParentOf(ctx)
	root.End()
	_, child := telemetry.StartIn(t.Context(), tel.Tracer(), stored, "agent.start")
	child.End()
	_, call := tel.Tracer().Start(t.Context(), "lazycloud.host.v1.HostService/ClaimTasks",
		trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attribute.String("rpc.system.name", "grpc")))
	call.End()
	passCtx, pass := tel.Tracer().Start(t.Context(), telemetry.PassPrefix+"place")
	_, idle := telemetry.Start(passCtx, "scheduling.idle")
	idle.End()
	_, placed := telemetry.StartFor(passCtx, stored, "scheduling.placement")
	placed.End()
	pass.End()
	server := httptest.NewServer(tel.EdgeHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	resp, err := http.Get(server.URL) //nolint:noctx // A local test server.
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	server.Close()
	if err := tel.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	spans := recv.spans()
	if len(spans) != 3 {
		t.Fatalf("exported %d spans, want submit, agent.start and scheduling.placement: %v", len(spans), spans)
	}
	byName := map[string]*tracepb.Span{}
	for _, s := range spans {
		byName[s.GetName()] = s
	}
	submit, start, placement := byName["submit"], byName["agent.start"], byName["scheduling.placement"]
	if submit == nil || start == nil || placement == nil || !bytes.Equal(start.GetTraceId(), submit.GetTraceId()) ||
		!bytes.Equal(start.GetParentSpanId(), submit.GetSpanId()) || !bytes.Equal(placement.GetTraceId(), submit.GetTraceId()) {
		t.Fatalf("agent.start and scheduling.placement are not in submit's trace: %v", spans)
	}
}
