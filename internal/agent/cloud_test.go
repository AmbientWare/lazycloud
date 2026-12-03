package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	imdsAccessKey = "ASIATESTACCESSKEY"
	imdsSecretKey = "test-secret-key"
	imdsSession   = "test-session-token"
	testRegion    = "us-east-2"
)

type imdsEmulator struct {
	*httptest.Server
	mu     sync.Mutex
	tokens map[string]bool
	minted int
	notice string
	gone   bool
}

func newIMDSEmulator(t *testing.T) *imdsEmulator {
	t.Helper()
	m := &imdsEmulator{tokens: map[string]bool{}}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.Close)
	return m
}

func (m *imdsEmulator) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.URL.Path == "/latest/api/token" {
		if r.Method != http.MethodPut || r.Header.Get("X-Aws-Ec2-Metadata-Token-Ttl-Seconds") == "" {
			http.Error(w, "token needs PUT with a TTL", http.StatusBadRequest)
			return
		}
		m.minted++
		token := fmt.Sprintf("token-%d", m.minted)
		m.tokens[token] = true
		w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
		_, _ = w.Write([]byte(token))
		return
	}
	if !m.tokens[r.Header.Get("X-Aws-Ec2-Metadata-Token")] {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/latest/meta-data/placement/region":
		_, _ = w.Write([]byte(testRegion))
	case "/latest/meta-data/iam/security-credentials/":
		_, _ = w.Write([]byte("lazycloud-node"))
	case "/latest/meta-data/iam/security-credentials/lazycloud-node":
		_ = json.NewEncoder(w).Encode(map[string]string{
			"Code": "Success", "Type": "AWS-HMAC", "AccessKeyId": imdsAccessKey, "SecretAccessKey": imdsSecretKey,
			"Token": imdsSession, "Expiration": time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339),
			"LastUpdated": time.Now().UTC().Format(time.RFC3339),
		})
	case "/latest/meta-data/spot/instance-action":
		if m.notice == "" {
			m.gone = true
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(m.notice))
	default:
		http.NotFound(w, r)
	}
}

func (m *imdsEmulator) expireTokens() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = map[string]bool{}
}

func (m *imdsEmulator) setNotice(action string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notice = fmt.Sprintf(`{"action": %q, "time": %q}`, action, at.UTC().Format(time.RFC3339))
}

func (m *imdsEmulator) clearNotice() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notice, m.gone = "", false
}

// noticeReadGone reports whether a read since clearNotice found no notice.
// The host reads one at a time, so every earlier read has been handled.
func (m *imdsEmulator) noticeReadGone() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gone
}

func presignedSignature(t *testing.T, identity *hostproto.CloudIdentity, hostID string) string {
	t.Helper()
	u, err := url.Parse(identity.GetUrl())
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	signedAt, err := time.Parse("20060102T150405Z", query.Get("X-Amz-Date"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-SignedHeaders", "X-Amz-Signature", "X-Amz-Security-Token"} {
		query.Del(key)
	}
	u.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(context.Background(), identity.GetMethod(), u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(hostIDHeader, hostID)
	credentials := aws.Credentials{AccessKeyID: imdsAccessKey, SecretAccessKey: imdsSecretKey, SessionToken: imdsSession}
	emptyBody := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	signed, _, err := v4.NewSigner().PresignHTTP(context.Background(), credentials, request, emptyBody, "sts", testRegion, signedAt)
	if err != nil {
		t.Fatal(err)
	}
	resigned, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	return resigned.Query().Get("X-Amz-Signature")
}

func TestCloudIdentityIsAPresignedCallerIdentityRequest(t *testing.T) {
	t.Parallel()
	metadata := newIMDSEmulator(t)
	hostID := uuid.NewString()
	identity, err := cloudIdentity(t.Context(), newIMDS(metadata.URL), hostID)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(identity.GetUrl())
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	if identity.GetHostId() != hostID || identity.GetMethod() != http.MethodGet || u.Host != "sts."+testRegion+".amazonaws.com" ||
		query.Get("Action") != "GetCallerIdentity" || query.Get("X-Amz-Security-Token") != imdsSession ||
		!strings.HasPrefix(query.Get("X-Amz-Credential"), imdsAccessKey+"/") || !strings.HasSuffix(query.Get("X-Amz-Credential"), "/"+testRegion+"/sts/aws4_request") {
		t.Fatalf("presigned request %s %s", identity.GetMethod(), identity.GetUrl())
	}
	if !slices.Contains(strings.Split(query.Get("X-Amz-SignedHeaders"), ";"), "lazycloud-host-id") {
		t.Fatalf("the signature does not cover the host id: %s", query.Get("X-Amz-SignedHeaders"))
	}
	if identity.GetHeaders()[http.CanonicalHeaderKey(hostIDHeader)] != hostID {
		t.Fatalf("headers %v", identity.GetHeaders())
	}
	if got := query.Get("X-Amz-Signature"); got == "" || got != presignedSignature(t, identity, hostID) {
		t.Fatalf("signature %q does not validate", got)
	}
	if presignedSignature(t, identity, uuid.NewString()) == query.Get("X-Amz-Signature") {
		t.Fatal("the signature validates for another host id")
	}
}
