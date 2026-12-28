package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

type queryKey struct{}

func withQuery(f StrictHandlerFunc, _ string) StrictHandlerFunc {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		return f(context.WithValue(ctx, queryKey{}, edge.QueryArguments(r.URL.RawQuery)), w, r, request)
	}
}

func invocationQuery(ctx context.Context) url.Values {
	query, _ := ctx.Value(queryKey{}).(url.Values)
	out := url.Values{}
	for key, values := range query {
		if key != "wait_seconds" {
			out[key] = values
		}
	}
	return out
}

func invokeWait(ctx context.Context, seconds *int) time.Duration {
	if seconds == nil {
		seconds = new(int(edge.InvokeWait / time.Second))
	}
	return waitFor(ctx, seconds)
}

func (s *server) invoke(ctx context.Context, ws identity.Workspace, app, function string, release *uuid.UUID, body *apitypes.InvocationBody, wait *int) (apitypes.Invocation, *execution.Result, error) {
	var raw []byte
	if body != nil {
		raw = *body
	}
	arguments, err := edge.InvocationArguments(raw, invocationQuery(ctx))
	if err != nil {
		return apitypes.Invocation{}, nil, errors.Join(errInvalidRequest, err)
	}
	req := execution.SubmitRequest{Workspace: ws.ID, App: app, Function: function, Release: release, SubmittedBy: submitterFrom(ctx)}
	return edge.Invoke(ctx, s.owners.Execution, s.owners.Listener, req, arguments, invokeWait(ctx, wait))
}

func (s *server) InvokeFunction(ctx context.Context, req InvokeFunctionRequestObject) (InvokeFunctionResponseObject, error) {
	ws := workspaceFrom(ctx)
	out, result, err := s.invoke(ctx, ws, req.App, req.Name, nil, req.Body, req.Params.WaitSeconds)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return InvokeFunction200JSONResponse(out), nil
	}
	return s.resultSent(ctx, ws.ID, *result, InvokeFunction200JSONResponse(out).VisitInvokeFunctionResponse), nil
}

func (s *server) ListDomains(ctx context.Context, req ListDomainsRequestObject) (ListDomainsResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	var after string
	if err := apitypes.DecodeCursor(pick.Value(req.Params.Cursor), &after); err != nil {
		return nil, err
	}
	domains, next, err := s.owners.Edge.ListDomains(ctx, p.User, after, pick.Or(req.Params.Limit, 100))
	if err != nil {
		return nil, err
	}
	out := ListDomains200JSONResponse{Domains: domains}
	if next != "" {
		out.NextCursor = new(apitypes.EncodeCursor(next))
	}
	return out, nil
}

func (s *server) CreateDomain(ctx context.Context, req CreateDomainRequestObject) (CreateDomainResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	domain, err := s.owners.Edge.CreateDomain(ctx, p.User, req.Body.Hostname)
	if err != nil {
		return nil, err
	}
	return CreateDomain201JSONResponse(domain), nil
}

func (s *server) GetDomain(ctx context.Context, req GetDomainRequestObject) (GetDomainResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	domain, err := s.owners.Edge.GetDomain(ctx, p.User, req.Hostname)
	if err != nil {
		return nil, err
	}
	return GetDomain200JSONResponse(domain), nil
}

func (s *server) DeleteDomain(ctx context.Context, req DeleteDomainRequestObject) (DeleteDomainResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.owners.Edge.DeleteDomain(ctx, p.User, req.Hostname); err != nil {
		return nil, err
	}
	return DeleteDomain204Response{}, nil
}
