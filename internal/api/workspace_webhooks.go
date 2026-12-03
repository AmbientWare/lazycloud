package api

import (
	"context"

	"github.com/AmbientWare/lazycloud/internal/pick"
)

func (s *server) ListWebhooks(ctx context.Context, req ListWebhooksRequestObject) (ListWebhooksResponseObject, error) {
	ws := workspaceFrom(ctx)
	page, err := s.owners.Webhooks.List(ctx, ws.ID, pick.Value(req.Params.Cursor), pick.Or(req.Params.Limit, defaultPageSize))
	if err != nil {
		return nil, err
	}
	return ListWebhooks200JSONResponse(page), nil
}

func (s *server) CreateWebhook(ctx context.Context, req CreateWebhookRequestObject) (CreateWebhookResponseObject, error) {
	ws := workspaceFrom(ctx)
	webhook, err := s.owners.Webhooks.Create(ctx, ws.ID, *req.Body)
	if err != nil {
		return nil, err
	}
	return CreateWebhook201JSONResponse(webhook), nil
}

func (s *server) UpdateWebhook(ctx context.Context, req UpdateWebhookRequestObject) (UpdateWebhookResponseObject, error) {
	ws := workspaceFrom(ctx)
	webhook, err := s.owners.Webhooks.Update(ctx, ws.ID, req.Webhook, *req.Body)
	if err != nil {
		return nil, err
	}
	return UpdateWebhook200JSONResponse(webhook), nil
}

func (s *server) DeleteWebhook(ctx context.Context, req DeleteWebhookRequestObject) (DeleteWebhookResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.owners.Webhooks.Delete(ctx, ws.ID, req.Webhook); err != nil {
		return nil, err
	}
	return DeleteWebhook204Response{}, nil
}

func (s *server) TestWebhook(ctx context.Context, req TestWebhookRequestObject) (TestWebhookResponseObject, error) {
	ws := workspaceFrom(ctx)
	delivery, err := s.owners.Webhooks.Test(ctx, ws.ID, req.Webhook)
	if err != nil {
		return nil, err
	}
	return TestWebhook202JSONResponse(delivery), nil
}

func (s *server) ListWebhookDeliveries(ctx context.Context, req ListWebhookDeliveriesRequestObject) (ListWebhookDeliveriesResponseObject, error) {
	ws := workspaceFrom(ctx)
	page, err := s.owners.Webhooks.Deliveries(ctx, ws.ID, req.Webhook, pick.Value(req.Params.Cursor), pick.Or(req.Params.Limit, defaultPageSize))
	if err != nil {
		return nil, err
	}
	return ListWebhookDeliveries200JSONResponse(page), nil
}
