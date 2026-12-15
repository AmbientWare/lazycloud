package api

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func (s *server) UpdateUser(ctx context.Context, req UpdateUserRequestObject) (UpdateUserResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	var u identity.User
	switch b := req.Body; {
	case b.Role != nil:
		u, err = s.owners.Identity.SetUserRole(ctx, p, identity.UserID(req.User), identity.PlatformRole(*b.Role))
	case b.Status != nil:
		u, err = s.owners.Identity.SetUserStatus(ctx, p, identity.UserID(req.User), identity.UserStatus(*b.Status))
	default:
		return nil, errInvalidRequest
	}
	if err != nil {
		return nil, err
	}
	return UpdateUser200JSONResponse(userOut(u)), nil
}

func (s *server) ListFeedback(ctx context.Context, req ListFeedbackRequestObject) (ListFeedbackResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	f := identity.FeedbackFilter{Kind: (*identity.FeedbackKind)(req.Params.Kind), Search: pick.Value(req.Params.Search)}
	page, err := s.owners.Identity.ListFeedback(ctx, p, f, (*identity.FeedbackID)(req.Params.Cursor), pick.Or(req.Params.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	out := ListFeedback200JSONResponse{Feedback: make([]apitypes.Feedback, len(page.Feedback)), NextCursor: (*uuid.UUID)(page.Next)}
	for n, f := range page.Feedback {
		out.Feedback[n] = apitypes.Feedback{
			Id: uuid.UUID(f.ID), Kind: apitypes.FeedbackKind(f.Kind), Message: f.Message, Author: userOut(f.Author), CreatedAt: f.CreatedAt,
		}
	}
	return out, nil
}

func (s *server) DeleteFeedback(ctx context.Context, req DeleteFeedbackRequestObject) (DeleteFeedbackResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.owners.Identity.DeleteFeedback(ctx, p, identity.FeedbackID(req.Feedback)); err != nil {
		return nil, err
	}
	return DeleteFeedback204Response{}, nil
}

func (s *server) SubmitFeedback(ctx context.Context, req SubmitFeedbackRequestObject) (SubmitFeedbackResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.owners.Identity.SubmitFeedback(ctx, p, identity.FeedbackKind(req.Body.Kind), req.Body.Message); err != nil {
		return nil, err
	}
	return SubmitFeedback204Response{}, nil
}

func (s *server) SubmitEnterpriseInquiry(ctx context.Context, req SubmitEnterpriseInquiryRequestObject) (SubmitEnterpriseInquiryResponseObject, error) {
	if err := s.owners.Notifications.SubmitInquiry(ctx, *req.Body); err != nil {
		return nil, err
	}
	return SubmitEnterpriseInquiry204Response{}, nil
}

func (s *server) GetAdminAlerts(ctx context.Context, _ GetAdminAlertsRequestObject) (GetAdminAlertsResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	a, err := s.owners.Notifications.AdminAlerts(ctx)
	if err != nil {
		return nil, err
	}
	return GetAdminAlerts200JSONResponse(a), nil
}

func (s *server) SetAdminAlerts(ctx context.Context, req SetAdminAlertsRequestObject) (SetAdminAlertsResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	if err := s.owners.Notifications.SetAdminAlerts(ctx, *req.Body); err != nil {
		return nil, err
	}
	return SetAdminAlerts200JSONResponse(*req.Body), nil
}

func (s *server) GetAdminMetrics(ctx context.Context, req GetAdminMetricsRequestObject) (GetAdminMetricsResponseObject, error) {
	if err := s.admin(ctx); err != nil {
		return nil, err
	}
	width, buckets := 24*time.Hour, 7
	switch pick.Or(req.Params.Range, apitypes.N7d) {
	case apitypes.N24h:
		width, buckets = time.Hour, 24
	case apitypes.N7d:
	case apitypes.N30d:
		buckets = 30
	}
	metrics, err := s.owners.Observability.PlatformMetrics(ctx, width, buckets)
	if err != nil {
		return nil, err
	}
	return GetAdminMetrics200JSONResponse(metrics), nil
}
