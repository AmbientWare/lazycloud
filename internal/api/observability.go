package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	changeHeartbeat    = 15 * time.Second
	changeWriteTimeout = 10 * time.Second
)

func (s *server) StreamChanges(ctx context.Context, req StreamChangesRequestObject) (StreamChangesResponseObject, error) {
	ws := workspaceFrom(ctx)
	var after *int64
	if id := req.Params.LastEventID; id != nil {
		seq, err := strconv.ParseInt(*id, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: Last-Event-ID is not an event id", errInvalidRequest)
		}
		after = &seq
	}
	sub, resume, err := s.owners.Changes.Subscribe(ws.ID, s.streamOwner(ctx), after)
	if err != nil {
		return nil, err
	}
	return changeStream{ctx: ctx, hub: s.owners.Changes, sub: sub, resume: resume}, nil
}

func (s *server) streamOwner(ctx context.Context) string {
	if c, ok := containerFrom(ctx); ok {
		return "container:" + c.Container.String()
	}
	p, _ := principalFrom(ctx)
	return "user:" + uuid.UUID(p.User).String()
}

type changeStream struct {
	// ctx is the request's context; the generated visitor does not pass one.
	ctx    context.Context // Lives for one response.
	hub    *observability.Changes
	sub    *observability.Subscription
	resume observability.Resume
}

func (c changeStream) VisitStreamChangesResponse(w http.ResponseWriter) error {
	defer c.sub.Close()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// Proxies such as nginx otherwise buffer the stream.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	write := func(b []byte) bool {
		if extendWriteDeadline(rc, changeWriteTimeout) != nil {
			return false
		}
		_, err := w.Write(b)
		return err == nil
	}
	flush := func() bool { return rc.Flush() == nil }
	if !write([]byte(": connected\n\n")) {
		return nil
	}
	if c.resume.Reset {
		if !write(resetFrame(observability.ResetUnknownCursor, c.resume.Latest, c.resume.Latest != 0)) {
			return nil
		}
	}
	for _, e := range c.resume.Replay {
		if !write(e.Frame) {
			return nil
		}
	}
	if !flush() {
		return nil
	}
	heartbeat := time.NewTicker(changeHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return nil
		case <-c.hub.Done():
			return nil
		case e := <-c.sub.Events():
			if !write(e.Frame) {
				return nil
			}
			for more := true; more; {
				select {
				case e := <-c.sub.Events():
					if !write(e.Frame) {
						return nil
					}
				default:
					more = false
				}
			}
		case <-c.sub.Reset():
			reason := c.sub.TakeReset()
			if reason == "" {
				continue
			}
			latest, ok := c.hub.Latest()
			if !write(resetFrame(reason, latest, ok)) {
				return nil
			}
		case <-heartbeat.C:
			if !write([]byte(": heartbeat\n\n")) {
				return nil
			}
		}
		if !flush() {
			return nil
		}
	}
}

func resetFrame(reason observability.ResetReason, latest int64, known bool) []byte {
	data, _ := json.Marshal(apitypes.ChangeReset{Reason: apitypes.ChangeResetReason(reason)}) // A fixed struct.
	frame := "event: reset\ndata: " + string(data) + "\n\n"
	if known {
		frame = "id: " + strconv.FormatInt(latest, 10) + "\n" + frame
	}
	return []byte(frame)
}

func (s *server) GetContainerMetrics(ctx context.Context, req GetContainerMetricsRequestObject) (GetContainerMetricsResponseObject, error) {
	ws := workspaceFrom(ctx)
	q := observability.MetricsQuery{Start: req.Params.Start, End: req.Params.End}
	if req.Params.StepSeconds != nil {
		step := time.Duration(*req.Params.StepSeconds) * time.Second
		q.Step = &step
	}
	metrics, err := s.owners.Observability.ContainerMetrics(ctx, ws.ID, execution.ContainerID(req.Container), q)
	if err != nil {
		return nil, err
	}
	return GetContainerMetrics200JSONResponse(metrics), nil
}

func (s *server) ListContainerLifecycles(ctx context.Context, req ListContainerLifecyclesRequestObject) (ListContainerLifecyclesResponseObject, error) {
	ws := workspaceFrom(ctx)
	ids := make([]execution.ContainerID, len(req.Body.ContainerIds))
	for i, id := range req.Body.ContainerIds {
		ids[i] = execution.ContainerID(id)
	}
	lifecycles, err := s.owners.Observability.ContainerLifecycles(ctx, ws.ID, ids)
	if err != nil {
		return nil, err
	}
	return ListContainerLifecycles200JSONResponse{Lifecycles: lifecycles}, nil
}

func (s *server) GetTaskCallGraph(ctx context.Context, req GetTaskCallGraphRequestObject) (GetTaskCallGraphResponseObject, error) {
	ws := workspaceFrom(ctx)
	graph, err := s.owners.Observability.TaskCallGraph(ctx, ws.ID, execution.TaskID(req.Task))
	if err != nil {
		return nil, err
	}
	return GetTaskCallGraph200JSONResponse(graph), nil
}

func rangeQuery(start, end *time.Time, windowSeconds *int) observability.RangeQuery {
	q := observability.RangeQuery{Start: start, End: end}
	if windowSeconds != nil {
		q.Width = time.Duration(*windowSeconds) * time.Second
	}
	return q
}

func (s *server) GetWorkloadPerformance(ctx context.Context, req GetWorkloadPerformanceRequestObject) (GetWorkloadPerformanceResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	perf, err := s.owners.Observability.WorkloadPerformance(ctx, ws.ID, uuid.UUID(id),
		rangeQuery(req.Params.Start, req.Params.End, req.Params.StepSeconds))
	if err != nil {
		return nil, err
	}
	return GetWorkloadPerformance200JSONResponse(perf), nil
}

func (s *server) GetWorkloadMetrics(ctx context.Context, req GetWorkloadMetricsRequestObject) (GetWorkloadMetricsResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	metrics, err := s.owners.Observability.WorkloadMetrics(ctx, ws.ID, uuid.UUID(id),
		rangeQuery(req.Params.Start, req.Params.End, req.Params.StepSeconds))
	if err != nil {
		return nil, err
	}
	return GetWorkloadMetrics200JSONResponse(metrics), nil
}

func (s *server) GetTaskMetrics(ctx context.Context, req GetTaskMetricsRequestObject) (GetTaskMetricsResponseObject, error) {
	ws := workspaceFrom(ctx)
	if req.Params.Function != nil && req.Params.App == nil {
		return nil, fmt.Errorf("%w: function needs app", errInvalidRequest)
	}
	metrics, err := s.owners.Observability.TaskMetrics(ctx, ws.ID, req.Params.Start, req.Params.End,
		observability.TaskFilter{App: req.Params.App, Function: req.Params.Function})
	if err != nil {
		return nil, err
	}
	return GetTaskMetrics200JSONResponse(metrics), nil
}

func (s *server) GetTaskActivity(ctx context.Context, req GetTaskActivityRequestObject) (GetTaskActivityResponseObject, error) {
	ws := workspaceFrom(ctx)
	activity, err := s.owners.Observability.TaskActivity(ctx, ws.ID,
		rangeQuery(req.Params.Start, req.Params.End, req.Params.StepSeconds), req.Params.App)
	if err != nil {
		return nil, err
	}
	return GetTaskActivity200JSONResponse(activity), nil
}

func (s *server) fullReachWorkspaces(ctx context.Context) ([]identity.Workspace, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	workspaces, err := s.owners.Identity.Workspaces(ctx, p)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(workspaces, func(ws identity.Workspace) bool { return ws.Role == identity.RoleViewer }), nil
}

func (s *server) GetAccountMetrics(ctx context.Context, _ GetAccountMetricsRequestObject) (GetAccountMetricsResponseObject, error) {
	workspaces, err := s.fullReachWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	containers, err := s.owners.Observability.ContainerCounts(ctx, workspaces)
	if err != nil {
		return nil, err
	}
	return GetAccountMetrics200JSONResponse{Containers: containers}, nil
}

func (s *server) GetAccountActivity(ctx context.Context, req GetAccountActivityRequestObject) (GetAccountActivityResponseObject, error) {
	workspaces, err := s.fullReachWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	q := observability.ActivityQuery{
		RangeQuery: rangeQuery(req.Params.Start, req.Params.End, req.Params.StepSeconds),
		Measure:    pick.Value(req.Params.Measure), Limit: pick.Or(req.Params.Limit, 5),
	}
	activity, err := s.owners.Observability.AccountActivity(ctx, workspaces, q)
	if err != nil {
		return nil, err
	}
	return GetAccountActivity200JSONResponse(activity), nil
}
