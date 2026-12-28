package imagefs

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// refusingStore answers every request as S3 answers a bad signature: 403
// with an error body that echoes the request, signature included.
func refusingStore(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>SignatureDoesNotMatch</Code>` +
			`<CanonicalRequest>GET ` + r.URL.String() + `</CanonicalRequest></Error>`))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestRefusedReadsKeepOnlyTheStoreErrorCode(t *testing.T) {
	t.Parallel()
	server := refusingStore(t)
	signed := server.URL + "/layer?X-Amz-Signature=secret"
	ix, _ := roundTrip(t, fileTar(t, "app", []byte("hi")))
	_, frameErr := frameReader(t).Read(t.Context(), ix, HTTPObject(server.Client(), func() string { return signed }), 0)
	_, _, indexErr := FetchIndex(t.Context(), server.Client(), signed)
	for name, err := range map[string]error{"frame": frameErr, "index": indexErr} {
		var refused *StatusError
		if !errors.As(err, &refused) || refused.Code != "SignatureDoesNotMatch" || strings.Contains(err.Error(), "secret") {
			t.Errorf("a refused %s read: %v", name, err)
		}
	}

	dropping := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	t.Cleanup(dropping.Close)
	dropped := HTTPObject(dropping.Client(), func() string { return dropping.URL + "/layer?X-Amz-Signature=secret" })
	if err := dropped.read(t.Context(), 0, make([]byte, 1)); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("a failed request reports %v", err)
	}
}
