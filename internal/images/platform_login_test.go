package images

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestPlatformECRLoginIsMintedAndReplacedBeforeItExpires(t *testing.T) {
	t.Parallel()
	var minted, lifetime atomic.Int64
	// The response shape of ECR GetAuthorizationToken in the AWS API
	// reference: a base64 "AWS:<password>" token and its expiry in epoch
	// seconds.
	ecr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken" {
			http.Error(w, "unexpected call", http.StatusBadRequest)
			return
		}
		n := minted.Add(1)
		token := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "AWS:token-%d", n))
		expires := time.Now().Add(time.Duration(lifetime.Load())).Unix()
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, _ = fmt.Fprintf(w, `{"authorizationData":[{"authorizationToken":%q,"expiresAt":%d}]}`, token, expires)
	}))
	defer ecr.Close()
	login := newPlatformLogin(Config{
		Registry: "123456789012.dkr.ecr.us-east-2.amazonaws.com",
		ECR: &aws.Config{
			BaseEndpoint: aws.String(ecr.URL),
			Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
			Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
		},
	})

	auth := func() string {
		t.Helper()
		a, err := login.auth(t.Context())
		if err != nil || a.Username != "AWS" {
			t.Fatalf("login %+v: %v", a, err)
		}
		return a.Password
	}
	lifetime.Store(int64(ecrRefresh - time.Minute))
	expiring, replaced := auth(), auth()
	if expiring == replaced {
		t.Fatalf("a login about to expire was handed out again: %s", expiring)
	}
	lifetime.Store(int64(12 * time.Hour))
	fresh, again := auth(), auth()
	if fresh == replaced || again != fresh {
		t.Fatalf("logins %s then %s after %s, want one new long-lived login reused", fresh, again, replaced)
	}
}
