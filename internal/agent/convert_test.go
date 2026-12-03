//go:build hostruntime

package agent

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
)

type layerServer struct {
	store     string
	partBytes int64
	mu        sync.Mutex
	layers    []*testLayer
}

type testLayer struct {
	blob, diffID    string
	dataBytes       int64
	sized, uploaded int
	etags           []string
}

const signature = "?X-Amz-Signature=secret"

func newLayerServer(t *testing.T, store string, layers []v1.Layer) *layerServer {
	t.Helper()
	s := &layerServer{store: store, partBytes: 1 << 10}
	for _, l := range layers {
		blob, err := l.Digest()
		if err != nil {
			t.Fatal(err)
		}
		diffID, err := l.DiffID()
		if err != nil {
			t.Fatal(err)
		}
		s.layers = append(s.layers, &testLayer{blob: blob.String(), diffID: diffID.String(), dataBytes: -1})
	}
	return s
}

func (s *layerServer) complete(r *hostproto.CompleteImageBuildRequest) *hostproto.CompleteImageBuildResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &hostproto.CompleteImageBuildResponse{}
	for n, l := range s.layers {
		for _, c := range r.GetConvertedLayers() {
			if c.GetBlobDigest() == l.blob {
				l.dataBytes = c.GetDataBytes()
				l.sized++
			}
		}
		for _, u := range r.GetUploadedLayers() {
			if u.GetBlobDigest() == l.blob {
				l.etags = u.GetPartEtags()
				l.uploaded++
			}
		}
		if l.uploaded > 0 {
			continue
		}
		upload := &hostproto.LayerUpload{BlobDigest: l.blob, DiffId: l.diffID}
		if l.dataBytes >= 0 {
			prefix := s.store + "/" + strconv.Itoa(n)
			upload.IndexUrl, upload.DataPartBytes = prefix+"/index"+signature, s.partBytes
			for p := range arith.CeilDiv(l.dataBytes, s.partBytes) {
				upload.DataPartUrls = append(upload.DataPartUrls, prefix+"/data/"+strconv.Itoa(int(p))+signature)
			}
		}
		resp.LayerUploads = append(resp.LayerUploads, upload)
	}
	return resp
}

func TestAgentConvertsTheLayersTheServerNames(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	registry := startTestRegistry(t)
	base := buildBase(t, registry)
	const partBytes = 1 << 20

	var mu sync.Mutex
	stored := map[string][]byte{}
	failed := map[string]bool{}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if r.Method != http.MethodPut || err != nil || r.ContentLength != int64(len(body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !failed[r.URL.Path] {
			failed[r.URL.Path] = true
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		stored[r.URL.Path] = body
		w.Header().Set("ETag", `"`+r.URL.Path+`"`)
	}))
	t.Cleanup(store.Close)

	var server *layerServer
	e.server.mu.Lock()
	e.server.answerBuild = func(r *hostproto.CompleteImageBuildRequest) *hostproto.CompleteImageBuildResponse {
		mu.Lock()
		defer mu.Unlock()
		if server == nil && r.GetDigest() != "" {
			var layers []v1.Layer
			ref, err := name.NewDigest(registry+"/lazycloud/images@"+r.GetDigest(), name.Insecure)
			if err == nil {
				var img v1.Image
				if img, err = remote.Image(ref); err == nil {
					layers, err = img.Layers()
				}
			}
			if err != nil {
				t.Error(err)
				return nil
			}
			server = newLayerServer(t, store.URL, layers)
			server.partBytes = partBytes
		}
		if server == nil {
			return &hostproto.CompleteImageBuildResponse{}
		}
		return server.complete(r)
	}
	e.server.mu.Unlock()
	e.startAgent()
	session := e.session()

	start := buildCommand(registry, "FROM "+base+"\nRUN <<'LAZYCLOUD_STEP'\nhead -c 3000000 /dev/urandom > /proof\nLAZYCLOUD_STEP\n")
	start.GetStart().GetBuild().CacheRef = ""
	container := start.GetStart().GetContainerId()
	exited := make(chan struct{})
	go func() {
		for {
			select {
			case <-e.server.builds:
			case <-exited:
				return
			}
		}
	}()
	session.send(t, start)
	session.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
	close(exited)
	mu.Lock()
	defer mu.Unlock()
	if server == nil {
		t.Fatal("the server never read the pushed image")
	}
	multipart := false
	for n, l := range server.layers {
		if l.sized != 1 || l.uploaded != 1 {
			t.Fatalf("layer %d was sized %d and uploaded %d times, want once each", n, l.sized, l.uploaded)
		}
		var data []byte
		for p, etag := range l.etags {
			path := "/" + strconv.Itoa(n) + "/data/" + strconv.Itoa(p)
			if etag != `"`+path+`"` {
				t.Fatalf("part %d of layer %d reported ETag %s", p, n, etag)
			}
			data = append(data, stored[path]...)
		}
		multipart = multipart || len(l.etags) > 1
		ix, err := imagefs.Unmarshal(stored["/"+strconv.Itoa(n)+"/index"])
		if err != nil {
			t.Fatal(err)
		}
		if string(ix.Layer) != l.diffID || ix.DataSize != int64(len(data)) || l.dataBytes != ix.DataSize {
			t.Fatalf("layer %d: index of %s with %d data bytes, got %d bytes", n, ix.Layer, ix.DataSize, len(data))
		}
		object := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		}))
		t.Cleanup(object.Close)
		frames, err := imagefs.NewFrameReader(1)
		if err != nil {
			t.Fatal(err)
		}
		for f := range ix.Frames {
			if _, err := frames.Read(t.Context(), ix, imagefs.HTTPObject(object.Client(), func() string { return object.URL }), f); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !multipart {
		t.Fatal("no layer was uploaded in more than one part")
	}
	if out := e.server.buildOutput(); strings.Contains(out, "secret") {
		t.Fatalf("the output holds a signed URL's signature:\n%s", out)
	}
}
