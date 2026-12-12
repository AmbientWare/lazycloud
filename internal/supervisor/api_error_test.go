package supervisor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

func TestAContainerAPIRefusalAnswersAStatusThatAgreesWithItsCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   codes.Code
		status int
		want   apitypes.ErrorCode
	}{
		{"the link is down", codes.Unavailable, http.StatusServiceUnavailable, apitypes.Unavailable},
		{"the host failed the call", codes.Internal, http.StatusServiceUnavailable, apitypes.Unavailable},
		{"too many calls are in flight", codes.ResourceExhausted, http.StatusTooManyRequests, apitypes.RateLimited},
		{"the call is not allowed", codes.PermissionDenied, http.StatusForbidden, apitypes.Forbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeStatusError(rec, status.Error(tc.code, tc.name))
			var body apitypes.Error
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q: %v", rec.Body.String(), err)
			}
			if rec.Code != tc.status || body.Code != tc.want || body.Code.HTTPStatus() != rec.Code {
				t.Fatalf("answered %d %q; want %d %q", rec.Code, body.Code, tc.status, tc.want)
			}
		})
	}
}
