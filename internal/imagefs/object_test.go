package imagefs

import (
	"bytes"
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

func TestHTTPObjectReadsFramesThroughPresignedURLs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	body := make([]byte, 2*FrameSize+FrameSize/2)
	_, _ = rand.Read(body)
	var data bytes.Buffer
	ix, err := Convert(ctx, bytes.NewReader(fileTar(t, "weights", body)), &data)
	if err != nil {
		t.Fatal(err)
	}

	testBucket := storagetest.Config(t).Bucket
	store := storagetest.Client()
	key := "imagefs-test/" + uuid.NewString() + "/data"
	if _, err := store.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(testBucket), Key: aws.String(key), Body: bytes.NewReader(data.Bytes()),
	}); err != nil {
		t.Fatal(err)
	}
	req, err := s3.NewPresignClient(store).PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(testBucket), Key: aws.String(key),
	}, s3.WithPresignExpires(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	granted := req.URL
	tampered, err := url.Parse(granted)
	if err != nil {
		t.Fatal(err)
	}
	query := tampered.Query()
	if !query.Has("X-Amz-Signature") {
		t.Fatalf("the presigned URL carries no signature: %v", slices.Collect(maps.Keys(query)))
	}
	query.Set("X-Amz-Signature", strings.Repeat("0", len(query.Get("X-Amz-Signature"))))
	tampered.RawQuery = query.Encode()

	current := granted
	object := HTTPObject(http.DefaultClient, func() string { return current })
	frames := map[int][]byte{}
	if frames[0], err = frameReader(t).Read(ctx, ix, object, 0); err != nil {
		t.Fatal(err)
	}
	current = tampered.String()
	var refused *StatusError
	if _, err = frameReader(t).Read(ctx, ix, object, 1); !errors.As(err, &refused) || refused.StatusCode != http.StatusForbidden {
		t.Fatalf("a read through a URL the store did not sign: %v", err)
	}
	current = granted
	if got := contents(t, ix, object, frames, ix.Entries[0]); !bytes.Equal(got, body) {
		t.Fatalf("read back %d bytes that differ from the %d written", len(got), len(body))
	}
}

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
