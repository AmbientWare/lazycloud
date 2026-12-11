package apitypes

import (
	"encoding/json"
	"net/http"
)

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
