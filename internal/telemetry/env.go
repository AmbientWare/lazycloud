package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
)

// StartFromEnv builds service's telemetry from the settings every binary shares:
//
//	LAZYCLOUD_OTLP_ENDPOINT       OTLP/gRPC collector host:port; unset turns tracing off
//	LAZYCLOUD_OTLP_INSECURE       "true" sends spans without TLS
//	LAZYCLOUD_TRACE_SAMPLE_RATIO  share of other new traces recorded, 0 to 1 (default 1)
//	LAZYCLOUD_EDGE_TRACE_SAMPLE_RATIO  share of workload requests and API reads traced, 0 to 1 (default 0.01)
//	LAZYCLOUD_METRICS_ADDR        address of the /metrics listener; unset serves none
//
// A trace that arrives sampled from another process is always recorded.
func StartFromEnv(ctx context.Context, service, version string) (*Telemetry, error) {
	cfg, err := configFromEnv(service, version)
	if err != nil {
		return nil, err
	}
	return New(ctx, cfg)
}

// StartOnHost builds the telemetry of a process on a host. With
// LAZYCLOUD_OTLP_ENDPOINT unset its spans go to the agent on
// HostTraceSocket and, when rootRatio is set, it records that share of the
// traces it starts instead of LAZYCLOUD_TRACE_SAMPLE_RATIO.
func StartOnHost(ctx context.Context, service, version string, rootRatio *float64) (*Telemetry, error) {
	cfg, err := configFromEnv(service, version)
	if err != nil {
		return nil, err
	}
	if cfg.OTLPEndpoint == "" {
		cfg.OTLPEndpoint, cfg.OTLPInsecure = "unix://"+HostTraceSocket, true
		if rootRatio != nil {
			cfg.SampleRatio = *rootRatio
		}
	}
	return New(ctx, cfg)
}

func configFromEnv(service, version string) (Config, error) {
	cfg := Config{
		Service: service, Version: version,
		OTLPEndpoint: os.Getenv("LAZYCLOUD_OTLP_ENDPOINT"),
		OTLPInsecure: os.Getenv("LAZYCLOUD_OTLP_INSECURE") == "true",
		MetricsAddr:  os.Getenv("LAZYCLOUD_METRICS_ADDR"),
		SampleRatio:  1, EdgeSampleRatio: 0.01,
	}
	for name, ratio := range map[string]*float64{
		"LAZYCLOUD_TRACE_SAMPLE_RATIO": &cfg.SampleRatio, "LAZYCLOUD_EDGE_TRACE_SAMPLE_RATIO": &cfg.EdgeSampleRatio,
	} {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < 0 || value > 1 {
			return Config{}, fmt.Errorf("%s %q is not a number from 0 to 1", name, raw)
		}
		*ratio = value
	}
	return cfg, nil
}

// LoggerFromEnv is service's logger on stderr in LAZYCLOUD_LOG_FORMAT, text
// or json, or fallback when unset.
func LoggerFromEnv(service string, fallback LogFormat) (*slog.Logger, error) {
	format := fallback
	switch raw := LogFormat(os.Getenv("LAZYCLOUD_LOG_FORMAT")); raw {
	case "":
	case LogText, LogJSON:
		format = raw
	default:
		return nil, fmt.Errorf("LAZYCLOUD_LOG_FORMAT %q is neither text nor json", raw)
	}
	return NewLogger(os.Stderr, format, service), nil
}
