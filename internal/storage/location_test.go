package storage_test

import (
	"net/url"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/identity"
	. "github.com/AmbientWare/lazycloud/internal/storage"
)

func TestPlatformHostsNameTheHostASignedUploadGoesTo(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"a store at its own endpoint": {Endpoint: "https://store.example:3900", Region: "garage", Bucket: "platform", AccessKeyID: "k", SecretAccessKey: "s"},
		"S3 in a region":              {Region: "eu-west-3", Bucket: "platform", AccessKeyID: "k", SecretAccessKey: "s"},
		"S3 with a dotted bucket":     {Region: "eu-west-3", Bucket: "platform.example", AccessKeyID: "k", SecretAccessKey: "s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := NewStorage(nil, cfg, nil)
			signed, err := s.SnapshotUploadURL(t.Context(), identity.WorkspaceID(uuid.New()), uuid.New())
			if err != nil {
				t.Fatal(err)
			}
			upload, err := url.Parse(signed)
			if err != nil {
				t.Fatal(err)
			}
			hosts, err := s.PlatformHosts()
			if err != nil || !slices.Equal(hosts, []string{upload.Hostname()}) {
				t.Fatalf("the platform's hosts are %v, %v; a signed upload goes to %s", hosts, err, upload.Hostname())
			}
		})
	}
	if hosts, err := NewStorage(nil, Config{Region: "eu-west-3"}, nil).PlatformHosts(); err != nil || len(hosts) != 0 {
		t.Fatalf("a server without a bucket names %v, %v; want none", hosts, err)
	}
}
