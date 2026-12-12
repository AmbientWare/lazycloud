package apitypes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// StatusClientClosed is the status of a request whose client left before
// it was answered.
const StatusClientClosed = 499

// WriteClientClosed answers a request whose client left before it was
// answered. The server would otherwise answer an empty 200, which a client
// that closed only its end of the connection reads as success.
func WriteClientClosed(w http.ResponseWriter) {
	WriteError(w, StatusClientClosed, Unavailable, "the request ended before it was answered")
}

// EndedFor is the refusal a request's context was ended for, if one was.
func EndedFor(ctx context.Context) (*Error, bool) {
	return errors.AsType[*Error](context.Cause(ctx))
}

// WriteJSON answers with status and body as JSON.
func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // The client is gone if this fails.
}

// WriteError answers with status and an Error of code and message.
func WriteError(w http.ResponseWriter, status int, code ErrorCode, message string) {
	WriteJSON(w, status, Error{Code: code, Message: message})
}

// HTTPStatus is the status the API answers an Error of code with.
func (code ErrorCode) HTTPStatus() int {
	switch code {
	case InvalidRequest, Unsupported:
		return http.StatusBadRequest
	case Unauthenticated:
		return http.StatusUnauthorized
	case PaymentRequired:
		return http.StatusPaymentRequired
	case Forbidden:
		return http.StatusForbidden
	case NotFound:
		return http.StatusNotFound
	case Conflict, LimitReached, TaskNotFinished:
		return http.StatusConflict
	case PayloadTooLarge:
		return http.StatusRequestEntityTooLarge
	case RateLimited, TooManyPendingTasks:
		return http.StatusTooManyRequests
	case Unavailable:
		return http.StatusServiceUnavailable
	case Internal:
	}
	return http.StatusInternalServerError
}
