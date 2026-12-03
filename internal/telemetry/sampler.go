package telemetry

import (
	"net/http"
	"strings"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// PassPrefix starts the name of a scheduler pass's span. A pass never
// starts a trace. Its steps for a container record in that container's
// trace, and a step for no container starts its own.
const PassPrefix = "scheduler."

const waitTasksPath = "/tasks/wait"

type rootSampler struct{ ratio, edge sdktrace.Sampler }

func (s rootSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	return s.pick(p).ShouldSample(p)
}

func (s rootSampler) pick(p sdktrace.SamplingParameters) sdktrace.Sampler {
	switch {
	case strings.HasPrefix(p.Name, PassPrefix):
		return sdktrace.NeverSample()
	case strings.HasPrefix(p.Name, "edge"):
		return s.edge
	}
	for _, a := range p.Attributes {
		switch v := a.Value.AsString(); a.Key {
		case semconv.RPCSystemNameKey:
			return sdktrace.NeverSample()
		case semconv.HTTPRequestMethodKey:
			if v == http.MethodGet || v == http.MethodHead {
				return s.edge
			}
		case semconv.URLPathKey:
			if strings.HasSuffix(v, waitTasksPath) {
				return s.edge
			}
		}
	}
	return s.ratio
}

func (s rootSampler) Description() string {
	return "RootSampler{" + s.ratio.Description() + ", edge and API reads " + s.edge.Description() + ", no pass or gRPC roots}"
}
