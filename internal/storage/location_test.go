package storage_test

import (
	"net"
	"net/url"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	. "github.com/AmbientWare/lazycloud/internal/storage"
)

// signedTo is the host:port a signed URL is sent to.
func signedTo(t *testing.T, signed string) string {
	t.Helper()
	to, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	port := to.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[to.Scheme]
	}
	return net.JoinHostPort(to.Hostname(), port)
}

func TestPlatformEndpointsAreWhereASignedUploadGoes(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"a store at its own endpoint": {Endpoint: "https://store.example:3900", Region: "garage", Bucket: "platform", AccessKeyID: "k", SecretAccessKey: "s"},
		"a store at an address":       {Endpoint: "http://172.17.0.1:23900", Region: "garage", Bucket: "platform", AccessKeyID: "k", SecretAccessKey: "s"},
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
			endpoints, err := s.PlatformEndpoints()
			if want := []string{signedTo(t, signed)}; err != nil || !slices.Equal(endpoints, want) {
				t.Fatalf("the platform's storage answers at %v, %v; a signed upload goes to %v", endpoints, err, want)
			}
		})
	}
	for name, cfg := range map[string]Config{
		"a server without a bucket": {Region: "eu-west-3"},
		// Nothing in a connection without TLS says which name it was opened
		// for, so a host has no way to forward only this one.
		"a named store without TLS": {Endpoint: "http://store.example:3900", Region: "garage", Bucket: "platform", AccessKeyID: "k", SecretAccessKey: "s"},
		// A host forwards what its containers send over IPv4.
		"a store at an IPv6 address": {Endpoint: "http://[fd00::1]:3900", Region: "garage", Bucket: "platform", AccessKeyID: "k", SecretAccessKey: "s"},
	} {
		if endpoints, err := NewStorage(nil, cfg, nil).PlatformEndpoints(); err != nil || len(endpoints) != 0 {
			t.Fatalf("%s names %v, %v; want none", name, endpoints, err)
		}
	}
}

func TestWorkspaceEndpointsAreWhereASignedVolumeWriteGoesBeforeAndAfterTheBucketIsMade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, volumeSpec)
	s := f.storage
	before, err := s.WorkspaceEndpoints(ctx, f.ws)
	if err != nil || len(before) != 1 {
		t.Fatalf("a workspace whose bucket is not made yet answers at %v, %v; want the one address it will have", before, err)
	}
	if _, err := s.CreateVolume(ctx, f.ws, "data"); err != nil {
		t.Fatal(err)
	}
	put, err := s.PresignVolumeFile(ctx, f.ws, "data", apitypes.PresignVolumeFileRequest{Path: "a.txt", Method: apitypes.PresignVolumeFileRequestMethodPut})
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.WorkspaceEndpoints(ctx, f.ws)
	if want := []string{signedTo(t, put.Url)}; err != nil || !slices.Equal(after, want) || !slices.Equal(before, want) {
		t.Fatalf("the workspace's storage answered at %v before its bucket was made and %v after, %v; a signed write goes to %v", before, after, err, want)
	}
}
