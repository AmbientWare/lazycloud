package diskengine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

func TestStoreRefreshesCredentialsBeforeExpiry(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	fetch := store.Credentials
	for name, c := range map[string]struct {
		expiresIn time.Duration
		asksAgain bool
		refused   bool
	}{
		"far from expiry":   {expiresIn: credentialMargin + time.Hour},
		"within the margin": {expiresIn: credentialMargin / 2, asksAgain: true},
		"expired":           {expiresIn: -time.Second, refused: true},
	} {
		var calls atomic.Int32
		store.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			calls.Add(1)
			current, err := fetch.Retrieve(ctx)
			current.CanExpire, current.Expires = true, time.Now().Add(c.expiresIn)
			return current, err
		})
		objects, err := openStore(store)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := objects.Put(t.Context(), "present", []byte("x")); (err != nil) != c.refused {
				t.Fatalf("%s: a put returned %v", name, err)
			}
		}
		if again := calls.Load() > 1; !c.refused && again != c.asksAgain {
			t.Errorf("%s: asked for credentials %d times over two puts", name, calls.Load())
		}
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
