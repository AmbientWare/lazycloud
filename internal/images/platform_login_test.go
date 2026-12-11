package images

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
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

func TestADeletedImagesCopyIsRemovedFromECR(t *testing.T) {
	t.Parallel()
	const registry = "123456789012.dkr.ecr.us-east-2.amazonaws.com"
	digest := "sha256:" + strings.Repeat("ab", 32)
	// The request and response shapes of ECR BatchDeleteImage in the AWS
	// API reference. Each repository answers the way ECR does for one
	// outcome.
	var mu sync.Mutex
	var asked []string
	ecr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RepositoryName string `json:"repositoryName"`
			ImageIDs       []struct {
				ImageDigest string `json:"imageDigest"`
			} `json:"imageIds"`
		}
		if r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.BatchDeleteImage" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || len(body.ImageIDs) != 1 {
			http.Error(w, "unexpected call", http.StatusBadRequest)
			return
		}
		mu.Lock()
		asked = append(asked, body.RepositoryName+"@"+body.ImageIDs[0].ImageDigest)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		failure := func(code string) {
			_, _ = fmt.Fprintf(w, `{"imageIds":[],"failures":[{"imageId":{"imageDigest":%q},"failureCode":%q,"failureReason":"reason"}]}`, digest, code)
		}
		switch path.Base(body.RepositoryName) {
		case "held":
			_, _ = fmt.Fprintf(w, `{"imageIds":[{"imageDigest":%q}],"failures":[]}`, digest)
		case "gone":
			failure("ImageNotFound")
		case "referenced":
			failure("ImageReferencedByManifestList")
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"__type":"RepositoryNotFoundException","message":"no such repository"}`)
		}
	}))
	defer ecr.Close()
	config := Config{
		Registry: registry, Repository: "lazycloud/workload-images",
		ECR: &aws.Config{
			BaseEndpoint: aws.String(ecr.URL),
			Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
			Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
		},
	}
	i := &Images{config: config, login: newPlatformLogin(config)}
	stored := func(name string) string {
		return registry + "/lazycloud/workload-images/filesystems/" + name + "@" + digest
	}

	for _, name := range []string{"held", "gone", "never-pushed"} {
		if err := i.deleteStored(t.Context(), stored(name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := i.deleteStored(t.Context(), stored("referenced")); err == nil || !strings.Contains(err.Error(), "ImageReferencedByManifestList") {
		t.Fatalf("an image ECR refused to delete counts as deleted: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "lazycloud/workload-images/filesystems/held@" + digest; len(asked) != 4 || asked[0] != want {
		t.Fatalf("ECR was asked to delete %v, want %s first", asked, want)
	}
}

func TestADeletedWorkspacesRepositoryIsRemovedFromECR(t *testing.T) {
	t.Parallel()
	const registry = "123456789012.dkr.ecr.us-east-2.amazonaws.com"
	// The request and error shapes of ECR DeleteRepository in the AWS API
	// reference. A repository that holds images is deleted only with force.
	var mu sync.Mutex
	var asked []string
	ecr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RepositoryName string `json:"repositoryName"`
			Force          bool   `json:"force"`
		}
		if r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.DeleteRepository" || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "unexpected call", http.StatusBadRequest)
			return
		}
		mu.Lock()
		asked = append(asked, body.RepositoryName)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch {
		case path.Base(body.RepositoryName) == "never-pushed":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"__type":"RepositoryNotFoundException","message":"no such repository"}`)
		case path.Base(body.RepositoryName) == "refused":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"__type":"KmsException","message":"refused"}`)
		case !body.Force:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"__type":"RepositoryNotEmptyException","message":"the repository holds images"}`)
		default:
			_, _ = fmt.Fprintf(w, `{"repository":{"repositoryName":%q}}`, body.RepositoryName)
		}
	}))
	defer ecr.Close()
	config := Config{
		Registry: registry, Repository: "lazycloud/workload-images",
		ECR: &aws.Config{
			BaseEndpoint: aws.String(ecr.URL),
			Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
			Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
		},
	}
	i := &Images{config: config, login: newPlatformLogin(config)}
	stored := func(name string) string { return registry + "/lazycloud/workload-images/cache/" + name }

	for _, name := range []string{"held", "never-pushed"} {
		if err := i.deleteStored(t.Context(), stored(name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := i.deleteStored(t.Context(), stored("refused")); err == nil || !strings.Contains(err.Error(), "KmsException") {
		t.Fatalf("a repository ECR refused to delete counts as deleted: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "lazycloud/workload-images/cache/held"; len(asked) != 3 || asked[0] != want {
		t.Fatalf("ECR was asked to delete %v, want %s first", asked, want)
	}
}
