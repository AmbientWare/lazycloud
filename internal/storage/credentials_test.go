package storage_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	. "github.com/AmbientWare/lazycloud/internal/storage"
)

// isolate keeps the default chain from reading this machine's AWS files or
// instance metadata.
func isolate(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
		"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

// TestSignedURLsOutlastCredentialRotation serves credentials the way the EKS
// Pod Identity agent does, with the fields the EKS user guide documents. The
// first ones it hands out are about to expire, as during a rotation.
func TestSignedURLsOutlastCredentialRotation(t *testing.T) {
	isolate(t)
	var mu sync.Mutex
	expiry := map[string]time.Time{}
	var rotating time.Time
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		key := fmt.Sprintf("key-%d", len(expiry))
		left := time.Hour
		if len(expiry) == 0 {
			left = 30 * time.Second
		}
		at := time.Now().Add(left).UTC().Truncate(time.Second)
		if len(expiry) == 0 {
			rotating = at
		}
		expiry[key] = at
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{
			"AccessKeyId": key, "SecretAccessKey": "pod-secret", "Token": "pod-session", "Expiration": at.Format(time.RFC3339),
		})
	}))
	t.Cleanup(endpoint.Close)
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", endpoint.URL+"/v1/credentials")
	s := NewStorage(nil, Config{Region: "us-east-2", Bucket: "b", LayerBucket: "l"}, compute.NewCompute(nil, nil, compute.Config{}))
	for range 2 {
		signed, expires, err := s.LayerReadURL(t.Context(), uuid.New(), LayerData, "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(signed)
		if err != nil {
			t.Fatal(err)
		}
		signer, _, _ := strings.Cut(parsed.Query().Get("X-Amz-Credential"), "/")
		mu.Lock()
		credentialsExpire, issued := expiry[signer]
		outgoing := rotating
		mu.Unlock()
		if !issued {
			t.Fatalf("the URL is signed by %q, which the endpoint never issued", signer)
		}
		if !expires.After(outgoing) {
			t.Fatalf("a URL signed during rotation expires %s, with the outgoing credentials at %s", expires, outgoing)
		}
		if expires.After(credentialsExpire) {
			t.Fatalf("a URL expiring %s outlives its credentials, which expire %s", expires, credentialsExpire)
		}
	}
}
