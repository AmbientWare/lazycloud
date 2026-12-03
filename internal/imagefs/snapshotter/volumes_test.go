package snapshotter

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

type upstream struct {
	mu      sync.Mutex
	gets    int
	refused int
	before  func(*http.Request)
	after   func(*http.Request)
}

func (u *upstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.mu.Lock()
	before := u.before
	u.mu.Unlock()
	if before != nil {
		before(r)
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	u.mu.Lock()
	after := u.after
	u.mu.Unlock()
	if after != nil {
		after(r)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if r.Method == http.MethodGet && !r.URL.Query().Has("list-type") && r.URL.Path != "/frame" {
		u.gets++
	}
	if err == nil && resp.StatusCode == http.StatusPreconditionFailed {
		u.refused++
	}
	return resp, err
}

func (u *upstream) counts() (int, int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.gets, u.refused
}

const (
	testKey       = "test-key-0123456789abcdef"
	testContainer = "6b8f3c64-0d1e-4b8e-9a51-2a3c9f0e7d11"
)

func testGrant(t *testing.T, bucket string) *imagefsproto.BucketGrant {
	t.Helper()
	cfg := storagetest.Config(t)
	return &imagefsproto.BucketGrant{
		Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: bucket, ForcePathStyle: true,
		AccessKeyId: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}
}

func volumeEndpoint(t *testing.T, ts *testStore, up *upstream) (*volumes, string) {
	t.Helper()
	return serveVolumes(t, ts, up, newTestCache(t, up, 32<<20))
}

func serveVolumes(t *testing.T, ts *testStore, up *upstream, c *frameCache) (*volumes, string) {
	t.Helper()
	ts.prefix = "volumes/" + uuid.NewString() + "/"
	v := newVolumes(c, &http.Client{Transport: up}, slog.New(slog.DiscardHandler))
	if err := v.grant(uuid.NewString(), testGrant(t, ts.bucket), testContainer, testKey, nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(v)
	t.Cleanup(srv.Close)
	return v, srv.URL + "/" + ts.bucket + "/" + ts.prefix
}

func randomBytes(seed byte, n int) []byte {
	p := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{seed}).Read(p)
	return p
}

func get(t *testing.T, url, byteRange string) (answer, []byte) {
	t.Helper()
	return send(t, http.MethodGet, url, byteRange, testKey)
}

type answer struct {
	StatusCode int
	Status     string
	Header     http.Header
}

func send(t *testing.T, method, url, byteRange, key string, header ...string) (answer, []byte) {
	t.Helper()
	var payload io.Reader
	if len(header)%2 == 1 {
		payload, header = strings.NewReader(header[len(header)-1]), header[:len(header)-1]
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, payload)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+key+"/20261013/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=0")
	if byteRange != "" {
		req.Header.Set("Range", "bytes="+byteRange)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{StatusCode: resp.StatusCode, Status: resp.Status, Header: resp.Header}, body
}

func TestVolumeReadsServeOneVersion(t *testing.T) {
	t.Parallel()
	ts := newTestStore(t)
	up := &upstream{}
	c := newTestCache(t, up, 64<<20)
	_, base := serveVolumes(t, ts, up, c)
	frames := readAheadFrames + 3
	old, changed := randomBytes(1, frames*volumeFrame), randomBytes(2, frames*volumeFrame)
	key := "weights.bin"
	put := func(body []byte) {
		if _, err := ts.client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String(ts.bucket), Key: aws.String(ts.prefix + key), Body: bytes.NewReader(body),
			ContentType: aws.String("application/x-weights"), Metadata: map[string]string{"symlink": "target"},
		}); err != nil {
			t.Error(err)
		}
	}
	put(old)

	resp, body := get(t, base+key, "0-1048575")
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, old[:1<<20]) {
		t.Fatalf("first read: %s, %d bytes", resp.Status, len(body))
	}
	if resp.Header.Get("Content-Type") != "application/x-weights" || resp.Header.Get("X-Amz-Meta-Symlink") != "target" ||
		resp.Header.Get("Etag") == "" || resp.Header.Get("Last-Modified") == "" ||
		resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-1048575/%d", len(old)) {
		t.Fatalf("the cached read answers headers %v", resp.Header)
	}
	c.background.Wait()
	if resp, body = get(t, base+key, "0-1048575"); resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, old[:1<<20]) {
		t.Fatalf("second read: %s", resp.Status)
	}

	var once sync.Once
	up.mu.Lock()
	up.before = func(r *http.Request) {
		if r.Header.Get("If-Match") != "" {
			once.Do(func() { put(changed) })
		}
	}
	up.mu.Unlock()
	last := int64(frames-1) * volumeFrame
	if resp, _ := get(t, base+key, fmt.Sprintf("%d-%d", last, last+99)); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a read of a frame the store refused is %s", resp.Status)
	}
	if _, refused := up.counts(); refused == 0 {
		t.Fatal("the store answered no 412 to a frame of the old version")
	}
	resp, body = get(t, base+key, fmt.Sprintf("%d-%d", last, last+99))
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, changed[last:last+100]) {
		t.Fatalf("the read after the change: %s, new bytes %v", resp.Status, bytes.Equal(body, changed[last:last+100]))
	}

	listedOld, listed := randomBytes(5, 2<<20), randomBytes(6, 2<<20)
	ts.put(t, "model.bin", listedOld)
	held, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	up.mu.Lock()
	up.after = func(r *http.Request) {
		if r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/model.bin") {
			first.Do(func() {
				close(held)
				<-release
			})
		}
	}
	up.mu.Unlock()
	type read struct {
		status int
		body   []byte
		err    error
	}
	reads := make(chan read, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"model.bin", nil)
		if err != nil {
			reads <- read{err: err}
			return
		}
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+testKey+"/20261013/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			reads <- read{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		reads <- read{status: resp.StatusCode, body: body, err: err}
	}()
	<-held
	ts.put(t, "model.bin", listed)
	bucket := strings.TrimSuffix(base, ts.prefix)
	if resp, body := get(t, bucket+"?list-type=2&prefix="+url.QueryEscape(ts.prefix), ""); resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("model.bin")) {
		t.Fatalf("listing: %s %s", resp.Status, body)
	}
	close(release)
	r := <-reads
	if r.err != nil || r.status != http.StatusOK || !bytes.Equal(r.body, listed) {
		t.Fatalf("the read after the listing answered %d, the new bytes %v: %v", r.status, bytes.Equal(r.body, listed), r.err)
	}
}

func TestVolumeWritesPassThrough(t *testing.T) {
	t.Parallel()
	ts := newTestStore(t)
	_, base := volumeEndpoint(t, ts, &upstream{})
	client := endpointClient(base, ts)
	ctx := t.Context()
	bucket := aws.String(ts.bucket)
	key := func(name string) *string { return aws.String(ts.prefix + name) }
	// GeeseFS's GETs carry no query string, as these do; the SDK's add one.
	read := func(name string) []byte {
		t.Helper()
		resp, body := get(t, base+name, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("read %s: %s", name, resp.Status)
		}
		return body
	}

	for n := range 64 {
		name := fmt.Sprintf("small/%02d", n)
		if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key(name), Body: bytes.NewReader([]byte(name))}); err != nil {
			t.Fatal(err)
		}
	}
	for n := range 64 {
		if name := fmt.Sprintf("small/%02d", n); string(read(name)) != name {
			t.Fatalf("%s reads back otherwise", name)
		}
	}

	first, second := randomBytes(7, 5<<20), randomBytes(8, 3<<20)
	whole := append(append([]byte{}, first...), second...)
	upload, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: bucket, Key: key("big")})
	if err != nil {
		t.Fatal(err)
	}
	var parts []types.CompletedPart
	for n, body := range [][]byte{first, second} {
		part, err := client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket: bucket, Key: key("big"), UploadId: upload.UploadId, PartNumber: aws.Int32(int32(n + 1)), Body: bytes.NewReader(body),
		})
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, types.CompletedPart{ETag: part.ETag, PartNumber: aws.Int32(int32(n + 1))})
	}
	if _, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: bucket, Key: key("big"), UploadId: upload.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read("big"), whole) {
		t.Fatal("the multipart upload reads back otherwise")
	}

	copied, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: bucket, Key: key("renamed")})
	if err != nil {
		t.Fatal(err)
	}
	parts = nil
	for n, r := range []string{"bytes=0-5242879", fmt.Sprintf("bytes=5242880-%d", len(whole)-1)} {
		part, err := client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
			Bucket: bucket, Key: key("renamed"), UploadId: copied.UploadId, PartNumber: aws.Int32(int32(n + 1)),
			CopySource: aws.String(ts.bucket + "/" + ts.prefix + "big"), CopySourceRange: aws.String(r),
		})
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, types.CompletedPart{ETag: part.CopyPartResult.ETag, PartNumber: aws.Int32(int32(n + 1))})
	}
	if _, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: bucket, Key: key("renamed"), UploadId: copied.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: key("big")}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read("renamed"), whole) {
		t.Fatal("the copy reads back otherwise")
	}
	if _, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: key("big")}); err == nil {
		t.Fatal("the deleted object is still there")
	}

	rewritten := randomBytes(9, 2<<20)
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key("renamed"), Body: bytes.NewReader(rewritten)}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read("renamed"), rewritten) {
		t.Fatal("a read right after a write returns the old bytes")
	}

	name := "dir with space/a+b/ünïcode.bin"
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key(name), Body: bytes.NewReader(rewritten)}); err != nil {
		t.Fatal(err)
	}
	// GeeseFS escapes keys as SigV4 does: every byte but unreserved ones
	// and "/".
	var escaped strings.Builder
	for _, c := range []byte(name) {
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || strings.IndexByte("-_.~/", c) >= 0 {
			escaped.WriteByte(c)
		} else {
			fmt.Fprintf(&escaped, "%%%02X", c)
		}
	}
	if !bytes.Equal(read(escaped.String()), rewritten) {
		t.Fatalf("%q reads back otherwise", name)
	}
}

func endpointClient(base string, ts *testStore) *s3.Client {
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(base[:len(base)-len("/"+ts.bucket+"/"+ts.prefix)]), UsePathStyle: true,
		Credentials:                credentials.NewStaticCredentialsProvider(testKey, testKey, ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

func TestTheVolumeEndpointRefusesOtherKeysAndPrefixes(t *testing.T) {
	t.Parallel()
	ts := newTestStore(t)
	v, base := volumeEndpoint(t, ts, &upstream{})
	ts.put(t, "file", []byte("volume"))
	bucket := base[:len(base)-len(ts.prefix)]
	if err := v.grant(uuid.NewString(), testGrant(t, "other-workspace-bucket"), uuid.NewString(), "other-workspace-key-0123", nil); err != nil {
		t.Fatal(err)
	}
	other := bucket[:len(bucket)-len(ts.bucket)-1] + "other-workspace-bucket/"
	deleteDisk := `<Delete><Object><Key>` + ts.prefix + `file</Key></Object><Object><Key>disks/x/index</Key></Object></Delete>`
	for _, c := range []struct {
		method, url, key string
		code             int
		header           []string
	}{
		{http.MethodGet, base + "file", testKey, http.StatusOK, nil},
		{http.MethodGet, base + "file", "another-key-0123456789", http.StatusForbidden, nil},
		{http.MethodGet, base + "file", "", http.StatusForbidden, nil},
		{http.MethodGet, bucket + "disks/" + uuid.NewString() + "/index", testKey, http.StatusForbidden, nil},
		{http.MethodPut, bucket + "disks/x", testKey, http.StatusForbidden, nil},
		{http.MethodGet, bucket + "?list-type=2&prefix=disks/", testKey, http.StatusForbidden, nil},
		{http.MethodGet, bucket + "?list-type=2&prefix=" + ts.prefix, testKey, http.StatusOK, nil},
		{http.MethodGet, bucket + "?list-type=2&prefix=" + ts.prefix + "&prefix=disks/", testKey, http.StatusForbidden, nil},
		{http.MethodGet, other + "volumes/x", testKey, http.StatusForbidden, nil},
		{http.MethodPut, base + "copied", testKey, http.StatusForbidden, []string{"X-Amz-Copy-Source", ts.bucket + "/disks/x/index"}},
		{http.MethodPost, bucket + "?delete", testKey, http.StatusForbidden, []string{deleteDisk}},
	} {
		if resp, _ := send(t, c.method, c.url, "", c.key, c.header...); resp.StatusCode != c.code {
			t.Errorf("%s %s with key %q: %s, want %d", c.method, c.url, c.key, resp.Status, c.code)
		}
	}

	released, releasedKey := uuid.NewString(), "other-container-key-0123"
	if err := v.grant(v.locked.buckets[ts.bucket].grant.workspace, testGrant(t, ts.bucket), released, releasedKey, nil); err != nil {
		t.Fatal(err)
	}
	if resp, _ := send(t, http.MethodGet, base+"file", "", releasedKey); resp.StatusCode != http.StatusOK {
		t.Fatalf("a second mount's key reads: %s", resp.Status)
	}
	if _, err := (volumeSources{volumes: v}).ReleaseVolumes(t.Context(), &imagefsproto.ReleaseVolumesRequest{ContainerId: released}); err != nil {
		t.Fatal(err)
	}
	if resp, _ := send(t, http.MethodGet, base+"file", "", releasedKey); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a released mount's key reads: %s", resp.Status)
	}
}
