package snapshotter

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func linkedCache(t *testing.T, up *upstream) *frameCache {
	t.Helper()
	cfg := testConfig("", up, slog.New(slog.DiscardHandler))
	cfg.CacheBytes, cfg.LinkDir = 64<<20, filepath.Join(t.TempDir(), "links")
	c, err := newFrameCache(t.Context(), t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.writer.Wait)
	t.Cleanup(c.background.Wait)
	return c
}

func link(c *frameCache, v *volumes, ts *testStore, name string) string {
	workspace := v.locked.buckets[ts.bucket].grant.workspace
	return filepath.Join(c.linkDir, workspace, strings.TrimSuffix(strings.TrimPrefix(ts.prefix, volumesPrefix), "/"), name)
}

func TestCompleteVolumeObjectsAreLinkedForWorkloads(t *testing.T) {
	t.Parallel()
	ts := newTestStore(t)
	up := &upstream{}
	c := linkedCache(t, up)
	v, base := serveVolumes(t, ts, up, c)
	old := randomBytes(21, 2*volumeFrame)
	ts.put(t, "weights", old)
	if resp, got := get(t, base+"weights", ""); resp.StatusCode != http.StatusOK || !bytes.Equal(got, old) {
		t.Fatalf("the read: %s", resp.Status)
	}
	path := link(c, v, ts, "weights")
	testkit.Eventually(t, "the object to be linked", func() bool { _, err := os.Stat(path); return err == nil })
	got, err := os.ReadFile(path) //nolint:gosec // the test's link
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("the linked file: %v, intact %v", err, bytes.Equal(got, old))
	}
	head, err := ts.client.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(ts.bucket), Key: aws.String(ts.prefix + "weights")})
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); !info.ModTime().Equal(aws.ToTime(head.LastModified)) {
		t.Fatalf("the linked file is dated %v, the object %v", info.ModTime(), aws.ToTime(head.LastModified))
	} else if info.Mode().Perm()&0o044 != 0o044 {
		t.Fatalf("the linked file is %v; a workload of any user opens it", info.Mode().Perm())
	}

	changed := randomBytes(22, 2*volumeFrame)
	ts.put(t, "weights", changed)
	time.Sleep(observationLife)
	if resp, got := get(t, base+"weights", "0-0"); resp.StatusCode != http.StatusPartialContent || got[0] != changed[0] {
		t.Fatalf("the read after the change: %s", resp.Status)
	}
	if got, err := os.ReadFile(path); err == nil && bytes.Equal(got, old) { //nolint:gosec // the test's link
		t.Fatal("the old version stays linked after the object changed")
	}
	c.background.Wait()
	testkit.Eventually(t, "the link to hold the changed object", func() bool { got, err := os.ReadFile(path); return err == nil && bytes.Equal(got, changed) })

	for _, name := range []string{"a", "b", "c", "d"} {
		ts.put(t, name, randomBytes(name[0], 2*volumeFrame))
		if resp, _ := get(t, base+name, ""); resp.StatusCode != http.StatusOK {
			t.Fatalf("read %s: %s", name, resp.Status)
		}
		c.background.Wait()
	}
	testkit.Eventually(t, "the object to be evicted", func() bool { _, err := os.Stat(path); return err != nil })
	for _, name := range []string{"a", "b", "c", "d"} {
		testkit.Eventually(t, name+" to be linked", func() bool { _, err := os.Stat(link(c, v, ts, name)); return err == nil })
	}
	testkit.Eventually(t, "the cache to fit its limit", func() bool { return diskBytes(t, c.dir) <= c.limit })
}

func TestPeersServeCachedFramesToGrantedHosts(t *testing.T) {
	t.Parallel()
	ts := newTestStore(t)
	key := randomBytes(1, 32)
	peerUp := &upstream{}
	peer, _ := serveVolumes(t, ts, peerUp, linkedCache(t, peerUp))
	workspace := peer.locked.buckets[ts.bucket].grant.workspace
	grant := testGrant(t, ts.bucket)
	grant.PeerKey = key
	if err := peer.grant(workspace, grant, testContainer, testKey, nil); err != nil {
		t.Fatal(err)
	}
	peerSrv := httptest.NewServer(peerServer{v: peer})
	t.Cleanup(peerSrv.Close)
	body := randomBytes(23, 3*volumeFrame)
	ts.put(t, "weights", body)
	peerEndpoint := httptest.NewServer(peer)
	t.Cleanup(peerEndpoint.Close)
	if resp, got := get(t, peerEndpoint.URL+"/"+ts.bucket+"/"+ts.prefix+"weights", ""); resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("the peer's own read: %s", resp.Status)
	}
	peer.cache.background.Wait()
	testkit.Eventually(t, "the peer to link weights", func() bool { _, err := os.Stat(link(peer.cache, peer, ts, "weights")); return err == nil })
	readerUp := &upstream{}
	reader := newVolumes(linkedCache(t, readerUp), &http.Client{Transport: readerUp}, slog.New(slog.DiscardHandler))
	if err := reader.grant(workspace, grant, testContainer, testKey, []string{strings.TrimPrefix(peerSrv.URL, "http://")}); err != nil {
		t.Fatal(err)
	}
	readerSrv := httptest.NewServer(reader)
	t.Cleanup(readerSrv.Close)
	readerBase := readerSrv.URL + "/" + ts.bucket + "/" + ts.prefix
	if resp, got := get(t, readerBase+"weights", ""); resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("the read through the peer: %s", resp.Status)
	}
	if gets, _ := readerUp.counts(); gets != 0 {
		t.Fatalf("a read the peer held made %d store GETs", gets)
	}

	o, _ := peer.observed(ts.bucket, ts.prefix+"weights")
	req := peerRequest{workspace: workspace, bucket: ts.bucket, key: ts.prefix + "weights", etag: o.version.etag}
	for name, header := range map[string]string{"unsigned": "", "another key": req.sign(randomBytes(2, 32), time.Now()), "stale": req.sign(key, time.Now().Add(-2*peerSkew))} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, peerSrv.URL+"/frame?"+req.query(), nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set(peerHeader, header)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("a peer request %s is %s", name, resp.Status)
		}
	}

	past := req
	past.frame = 1000
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, peerSrv.URL+"/frame?"+past.query(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set(peerHeader, past.sign(key, time.Now()))
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a frame past the object's end is %s", resp.Status)
	}

	goneUp := &upstream{}
	gone := newVolumes(linkedCache(t, goneUp), &http.Client{Transport: goneUp}, slog.New(slog.DiscardHandler))
	if err := gone.grant(workspace, grant, testContainer, testKey, []string{"127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	goneSrv := httptest.NewServer(gone)
	t.Cleanup(goneSrv.Close)
	if resp, got := get(t, goneSrv.URL+"/"+ts.bucket+"/"+ts.prefix+"weights", ""); resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("the read past a gone peer: %s", resp.Status)
	}
	if gets, _ := goneUp.counts(); gets == 0 {
		t.Fatal("the read past a gone peer reached no store")
	}
	gone.mu.Lock()
	down := gone.locked.peerDown["127.0.0.1:1"].After(time.Now())
	gone.mu.Unlock()
	if !down {
		t.Fatal("the gone peer is not left alone")
	}
}

func TestACacheStartKeepsTheLinkTreeDirectories(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "links")
	volume := filepath.Join(dir, "workspace", "volume")
	if err := os.MkdirAll(volume, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volume, "model.bin"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig("", http.DefaultTransport, slog.New(slog.DiscardHandler))
	cfg.LinkDir = dir
	c, err := newFrameCache(t.Context(), t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.writer.Wait)
	if _, err := os.Stat(filepath.Join(volume, "model.bin")); err == nil {
		t.Fatal("a file of the last life stays in the link tree")
	}
	if info, err := os.Stat(volume); err != nil || !info.IsDir() {
		t.Fatalf("the volume's directory: %v", err)
	}
}

type storedSource struct {
	name string
	n    int
}

func (s storedSource) key(frame int) frameKey { return frameKey{object: s.name, frame: frame} }
func (s storedSource) frameLen(int) int       { return volumeFrame }
func (s storedSource) fetch(context.Context, int) ([]byte, error) {
	return nil, errors.New("not fetched")
}
func (s storedSource) object() objectInfo { return objectInfo{size: int64(s.n) * volumeFrame} }

func TestAnObjectUnderStoreIsNotItsOwnVictim(t *testing.T) {
	t.Parallel()
	c := linkedCache(t, &upstream{})
	c.limit = 20 << 20
	a, b := storedSource{name: "a", n: 3}, storedSource{name: "b", n: 1}
	data := make([]byte, volumeFrame)
	for _, step := range []struct {
		src   storedSource
		frame int
	}{{a, 0}, {b, 0}, {a, 1}, {a, 2}} {
		if err := c.storeObjectFrame(step.src, step.src.key(step.frame), data); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if o := c.objects["a"]; o == nil || !o.complete() {
		t.Fatalf("object a after its last frame: %+v", o)
	}
	if c.objects["b"] != nil || c.used != 3*volumeFrame {
		t.Fatalf("the cache holds %d bytes beside a's %d", c.used, 3*volumeFrame)
	}
}
