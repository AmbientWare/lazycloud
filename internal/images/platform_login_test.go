package images

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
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

func TestRegistrySweepRetriesOnlyTheCopiesECRRefusesToDelete(t *testing.T) {
	t.Parallel()
	const registry = "123456789012.dkr.ecr.us-east-2.amazonaws.com"
	const base = "lazycloud/workload-images/"
	digest := "sha256:" + strings.Repeat("ab", 32)
	// ECR reports image failures in a successful BatchDeleteImage response
	// and repository failures as HTTP errors.
	ecr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RepositoryName string `json:"repositoryName"`
			Force          bool   `json:"force"`
			ImageIDs       []struct {
				ImageDigest string `json:"imageDigest"`
			} `json:"imageIds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		refuse := func(code string) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"__type":%q,"message":"refused"}`, code)
		}
		name := path.Base(body.RepositoryName)
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonEC2ContainerRegistry_V20150921.DeleteRepository":
			switch {
			case !strings.HasPrefix(body.RepositoryName, base+"cache/") || !body.Force:
				refuse("RepositoryNotEmptyException")
			case name == "never-pushed":
				refuse("RepositoryNotFoundException")
			case name == "refused":
				refuse("KmsException")
			default:
				_, _ = fmt.Fprintf(w, `{"repository":{"repositoryName":%q}}`, body.RepositoryName)
			}
		case "AmazonEC2ContainerRegistry_V20150921.BatchDeleteImage":
			if !strings.HasPrefix(body.RepositoryName, base+"filesystems/") || len(body.ImageIDs) != 1 || body.ImageIDs[0].ImageDigest != digest {
				http.Error(w, "unexpected image", http.StatusBadRequest)
				return
			}
			switch name {
			case "never-pushed":
				refuse("RepositoryNotFoundException")
			case "referenced", "gone":
				code := "ImageReferencedByManifestList"
				if name == "gone" {
					code = "ImageNotFound"
				}
				_, _ = fmt.Fprintf(w, `{"imageIds":[],"failures":[{"imageId":{"imageDigest":%q},"failureCode":%q,"failureReason":"reason"}]}`, digest, code)
			default:
				_, _ = fmt.Fprintf(w, `{"imageIds":[{"imageDigest":%q}],"failures":[]}`, digest)
			}
		default:
			http.Error(w, "unexpected call", http.StatusBadRequest)
		}
	}))
	defer ecr.Close()
	config := Config{
		Registry: registry, Repository: strings.TrimSuffix(base, "/"),
		ECR: &aws.Config{
			BaseEndpoint: aws.String(ecr.URL),
			Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
			Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
		},
	}
	pool := dbtest.New(t)
	i := &Images{pool: pool, queries: New(pool), config: config, login: newPlatformLogin(config)}
	image := func(name string) string { return registry + "/" + base + "filesystems/" + name + "@" + digest }
	cache := func(name string) string { return registry + "/" + base + "cache/" + name }
	queued := []string{image("held"), image("gone"), image("never-pushed"), image("referenced"), cache("held"), cache("never-pushed"), cache("refused")}
	dbtest.Exec(t, pool, "insert into image_reference_deletions (reference) select unnest($1::text[])", queued)
	if err := i.SweepLayers(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	got := dbtest.One[[]string](t, pool, "select array_agg(reference order by reference) from image_reference_deletions")
	if !slices.Equal(got, []string{cache("refused"), image("referenced")}) {
		t.Fatalf("registry copies left for retry: %v", got)
	}
}
