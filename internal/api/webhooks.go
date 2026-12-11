package api

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/notifications"
)

const maxWebhookBytes = 1 << 20

// Resend holds no token: the Svix signature stands in for one. Resend
// retries every delivery not acknowledged, including event types delivery
// records ignore. A refused delivery is logged with its id, so a message
// with no delivery report can be matched to the delivery that was refused.
func (s *server) receiveResendWebhook(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ResendWebhookSecret == "" {
		s.logger.ErrorContext(r.Context(), "a resend delivery arrived but LAZYCLOUD_RESEND_WEBHOOK_SECRET is not set")
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, "email webhooks are not configured")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		s.refuseResendDelivery(w, r, http.StatusRequestEntityTooLarge, apitypes.PayloadTooLarge, "the delivery is too large")
		return
	}
	err = notifications.VerifyWebhook(s.cfg.ResendWebhookSecret,
		r.Header.Get(notifications.WebhookIDHeader), r.Header.Get(notifications.WebhookTimestampHeader),
		r.Header.Get(notifications.WebhookSignatureHeader), body, time.Now())
	if errors.Is(err, notifications.ErrBadSignature) {
		s.refuseResendDelivery(w, r, http.StatusBadRequest, apitypes.InvalidRequest, err.Error())
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	event, err := notifications.ParseWebhook(body)
	if err != nil {
		s.refuseResendDelivery(w, r, http.StatusBadRequest, apitypes.InvalidRequest, "the delivery is not a readable Resend event")
		return
	}
	if event != nil {
		if _, err := s.owners.Notifications.RecordDelivery(r.Context(), *event); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) refuseResendDelivery(w http.ResponseWriter, r *http.Request, status int, code apitypes.ErrorCode, reason string) {
	s.logger.WarnContext(r.Context(), "refused a resend delivery",
		"delivery_id", r.Header.Get(notifications.WebhookIDHeader), "status", status, "reason", reason)
	apitypes.WriteError(w, status, code, reason)
}
