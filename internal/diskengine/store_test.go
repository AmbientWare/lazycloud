package diskengine

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestStoreRefreshesCredentialsBeforeExpiry(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	fetch := store.Credentials
	var calls atomic.Int32
	due := time.Now().Add(300 * time.Millisecond)
	store.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		calls.Add(1)
		current, err := fetch.Retrieve(ctx)
		current.CanExpire, current.Expires = true, due.Add(credentialMargin)
		return current, err
	})
	objects, err := openStore(store)
	if err != nil {
		t.Fatal(err)
	}
	head := func() {
		t.Helper()
		if err := objects.Put(t.Context(), "present", []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	head()
	head()
	if got := calls.Load(); got != 1 {
		t.Fatalf("asked for credentials %d times while the first were far from expiry", got)
	}
	testkit.Eventually(t, "a request within the margin asks for credentials again", func() bool {
		head()
		return calls.Load() == 2
	})

	store.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		current, err := fetch.Retrieve(ctx)
		current.CanExpire, current.Expires = true, time.Now().Add(-time.Second)
		return current, err
	})
	expired, err := openStore(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := expired.Put(t.Context(), "present", []byte("x")); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired credentials returned %v", err)
	}
}

func testStore(t *testing.T) Store {
	t.Helper()
	cfg := storagetest.Config(t)
	return Store{
		Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, ForcePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
	}
}
