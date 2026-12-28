package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// WriteProbe answers a health probe with status and a one-line body that
// no cache keeps.
func WriteProbe(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = fmt.Fprintln(w, body)
}

// RequestIDHeader carries the request id the server assigns, so a caller can
// quote it when reporting a problem.
const RequestIDHeader = "X-Request-Id"

type routeKey struct{}

type route struct {
	name string
	wait time.Duration
}

// SetRoute names the operation serving the request. Metrics, the span and
// the slow request log use it instead of the raw path, which holds ids.
func SetRoute(ctx context.Context, name string) {
	if r, ok := ctx.Value(routeKey{}).(*route); ok {
		r.name = name
	}
	trace.SpanFromContext(ctx).SetName(name)
}

// SetWait says how long the request may hold its answer because its caller
// asked it to, as a long poll does. The slow request log counts from then on,
// and leaves out a caller that goes away before it.
func SetWait(ctx context.Context, wait time.Duration) {
	if r, ok := ctx.Value(routeKey{}).(*route); ok {
		r.wait = wait
	}
}

// SlowRequest is how long a request may go unanswered before the slow
// request log records it.
const SlowRequest = 2 * time.Second

// HTTPHandler traces next, assigns each request an id that its logs carry,
// and records its operation, status and duration on t's registry. It logs
// at warn each request answered after SlowRequest or left by its caller
// before any answer, past any wait it asked for; a stream counts
// as answered once its headers are sent.
func (t *Telemetry) HTTPHandler(next http.Handler, logger *slog.Logger) http.Handler {
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "lazycloud_http_request_duration_seconds",
		Help:    "Public API request duration by operation and status, up to the end of the response.",
		Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 10, 60},
	}, []string{"operation", "status"})
	inFlight := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "lazycloud_http_requests_in_flight",
		Help: "Public API requests being served, including open streams.",
	})
	t.Registry.MustRegister(duration, inFlight)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set(RequestIDHeader, id)
		rt := &route{name: "unmatched"}
		ctx := context.WithValue(r.Context(), routeKey{}, rt)
		ctx = With(ctx, slog.String(KeyRequest, id))
		began := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK, began: began, caller: r.Context()}
		inFlight.Inc()
		defer func() {
			inFlight.Dec()
			took := time.Since(began)
			duration.WithLabelValues(rt.name, strconv.Itoa(recorder.status)).Observe(took.Seconds())
			answered, left := took, r.Context().Err() != nil
			if recorder.wroteHeader {
				answered, left = recorder.answered, recorder.left
			}
			if answered < rt.wait+SlowRequest && (!left || rt.wait > 0) {
				return
			}
			logger.WarnContext(ctx, "slow or abandoned request", "method", r.Method, "operation", rt.name,
				"status", recorder.status, "answered_after", answered, "duration", took,
				"caller_left", left, "cf_ray", r.Header.Get("Cf-Ray"))
		}()
		next.ServeHTTP(recorder, r.WithContext(ctx))
	})
	return otelhttp.NewHandler(inner, "http", t.publicTracing()...)
}

// EdgeHandler traces next, the edge serving workload traffic.
func (t *Telemetry) EdgeHandler(next http.Handler) http.Handler {
	return otelhttp.NewHandler(next, "edge", append(t.publicTracing(),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return "edge " + r.Method }))...)
}

// publicTracing makes otelhttp turn a caller's trace context into a link,
// so callers cannot choose what is sampled or join their spans to ours.
func (t *Telemetry) publicTracing() []otelhttp.Option {
	return []otelhttp.Option{
		otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }),
		otelhttp.WithTracerProvider(t.provider), otelhttp.WithPropagators(propagation.TraceContext{}),
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	began       time.Time
	caller      context.Context //nolint:containedctx // read when the answer starts
	answered    time.Duration
	left        bool
}

func (r *statusRecorder) answer() {
	if !r.wroteHeader {
		r.wroteHeader, r.answered, r.left = true, time.Since(r.began), r.caller.Err() != nil
	}
}

func (r *statusRecorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status = status
	}
	r.answer()
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.answer()
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush and deadlines.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
