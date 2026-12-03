package execution

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const rolloutTrace = 10 * time.Minute

type scaleUpCause int

const (
	scaleForDemand scaleUpCause = iota
	scaleForWarmMinimum
)

func scaleUpFor(warmMinimumOnly bool) scaleUpCause {
	if warmMinimumOnly {
		return scaleForWarmMinimum
	}
	return scaleForDemand
}

func (e *Execution) scaleUp(ctx context.Context, q *Queries, release uuid.UUID, count int, cause scaleUpCause) (context.Context, trace.Span, error) {
	var parent string
	if trace.SpanContextFromContext(ctx).IsValid() {
		var err error
		parent, err = q.ScaleUpTrace(ctx, ScaleUpTraceParams{ReleaseID: release, Rollout: cause == scaleForWarmMinimum, RolloutSeconds: rolloutTrace.Seconds()})
		if err != nil {
			return ctx, nil, fmt.Errorf("read the scale-up's trace: %w", err)
		}
	}
	ctx, span := telemetry.StartFor(ctx, parent, "execution.scale_up",
		trace.WithAttributes(attribute.String(telemetry.AttrRelease, release.String()), attribute.Int("lazycloud.containers", count)))
	return ctx, span, nil
}
