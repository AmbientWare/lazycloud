package api

import (
	"context"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func (s *server) ListHttpRequests(ctx context.Context, req ListHttpRequestsRequestObject) (ListHttpRequestsResponseObject, error) {
	ws := workspaceFrom(ctx)
	requests, next, err := s.owners.Edge.ListRequests(ctx, ws.ID, req.App, req.Params.Name, req.Params.Before, pick.Or(req.Params.Limit, 50))
	if err != nil {
		return nil, err
	}
	return ListHttpRequests200JSONResponse{Data: requests, Next: next}, nil
}

func (s *server) GetHttpRequest(ctx context.Context, req GetHttpRequestRequestObject) (GetHttpRequestResponseObject, error) {
	ws := workspaceFrom(ctx)
	out, err := s.owners.Edge.Request(ctx, ws.ID, req.HttpRequest)
	if err != nil {
		return nil, err
	}
	return GetHttpRequest200JSONResponse(out), nil
}

func (s *server) ListHttpRequestLogs(ctx context.Context, req ListHttpRequestLogsRequestObject) (ListHttpRequestLogsResponseObject, error) {
	ws := workspaceFrom(ctx)
	entries, err := s.owners.Execution.RequestLogs(ctx, uuid.UUID(ws.ID), req.HttpRequest, pick.Value(req.Params.After), pick.Or(req.Params.Limit, 1000))
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		// A request has no record until it ends, so one still being served
		// is known by the lines it wrote.
		wrote, err := s.owners.Execution.RequestWrote(ctx, uuid.UUID(ws.ID), req.HttpRequest)
		if err != nil {
			return nil, err
		}
		if !wrote {
			if _, err := s.owners.Edge.Request(ctx, ws.ID, req.HttpRequest); err != nil {
				return nil, err
			}
		}
	}
	out := ListHttpRequestLogs200JSONResponse{Data: make([]apitypes.ContainerLogEntry, len(entries))}
	for n, e := range entries {
		out.Data[n] = containerLogOut(e)
	}
	return out, nil
}
