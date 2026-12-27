package lazycloud

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

func objectStore(t *testing.T, serve route) *httptest.Server {
	t.Helper()
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the object store was sent a token: %s %s", r.Method, r.URL)
		}
		serve(w, r)
	}))
	t.Cleanup(store.Close)
	return store
}

func TestAStoredValueOfAnotherTypeIsAnError(t *testing.T) {
	stored := []byte(`{"a":1}`)
	newPlatform(t, map[string]route{
		"GET /queues/jobs/head":     replyJSON(map[string]any{"message": stored}),
		"GET /maps/m/entries/{key}": replyJSON(map[string]any{"key": "k", "value": stored}),
	})
	if got, _, err := (Queue[int]{Name: "jobs"}).Peek(t.Context()); err == nil {
		t.Errorf("a queue read an object as %d", got)
	}
	if got, _, err := (Map[int]{Name: "m"}).Get(t.Context(), "k"); err == nil {
		t.Errorf("a map read an object as %d", got)
	}
}

func TestAPopWhoseAnswerWasLostIsNotRepeated(t *testing.T) {
	platform := newPlatform(t, map[string]route{"POST /queues/jobs/pop": drop})
	_, _, err := Queue[int]{Name: "jobs"}.Pop(t.Context())
	var lost *ConnectionError
	if !errors.As(err, &lost) || len(platform.calls("POST /queues/jobs/pop")) != 1 {
		t.Fatalf("got %v after %d pops", err, len(platform.calls("POST /queues/jobs/pop")))
	}
}

func TestVolumeFilesGoStraightToTheObjectStore(t *testing.T) {
	var kept []byte
	failures := 2
	store := objectStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write(kept)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if failures--; failures >= 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		kept = body
	})
	platform := newPlatform(t, map[string]route{"POST /volumes/data/files/url": replyJSON(map[string]any{"url": store.URL + "/object?signature=s"})})
	volume := Volume{Name: "data"}
	if err := volume.WriteText(t.Context(), "dir/a.txt", "hello"); err != nil {
		t.Fatal(err)
	}
	if text, err := volume.ReadText(t.Context(), "dir/a.txt"); err != nil || text != "hello" {
		t.Fatalf("got %q, %v", text, err)
	}
	asked := platform.calls("POST /volumes/data/files/url")
	if request := read[api.PresignVolumeFileRequest](t, asked[0].body); request.Method != api.PresignVolumeFileRequestMethod(PresignPut) || request.Path != "dir/a.txt" {
		t.Fatalf("asked for %+v", request)
	}
}

func TestAPresignedURLsSignatureStaysOutOfErrors(t *testing.T) {
	store := objectStore(t, drop)
	newPlatform(t, map[string]route{"POST /volumes/data/files/url": replyJSON(map[string]any{"url": store.URL + "/object?signature=secret"})})
	_, err := Volume{Name: "data"}.ReadBytes(t.Context(), "a")
	var failed *StorageTransferError
	if !errors.As(err, &failed) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("got %v", err)
	}
}

func TestADownloadThatFailsKeepsTheFileThatWasThere(t *testing.T) {
	truncated := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("half"))
		_ = http.NewResponseController(w).Flush()
		drop(w, r)
	}
	whole := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("new")) }
	for name, test := range map[string]struct {
		serve route
		want  string
		fails bool
	}{
		"cut short every time": {serve: truncated, want: "old", fails: true},
		"cut short once":       {serve: inTurn(truncated, whole), want: "new"},
	} {
		t.Run(name, func(t *testing.T) {
			store := objectStore(t, test.serve)
			newPlatform(t, map[string]route{"POST /volumes/data/files/url": replyJSON(map[string]any{"url": store.URL})})
			folder := t.TempDir()
			path := filepath.Join(folder, "file")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := Volume{Name: "data"}.Get(t.Context(), "file", path)
			kept, readErr := os.ReadFile(path)
			if (err != nil) != test.fails || readErr != nil || string(kept) != test.want {
				t.Fatalf("got %v, file %q", err, kept)
			}
			if left, _ := os.ReadDir(folder); len(left) != 1 {
				t.Fatalf("left %v behind", left)
			}
		})
	}
}

type partStore struct {
	mu    sync.Mutex
	parts map[string]int64
}

func (s *partStore) put(w http.ResponseWriter, r *http.Request) {
	size, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.parts[r.URL.Path] = size
	w.Header().Set("ETag", "etag"+r.URL.Path)
}

func TestALargeFileIsUploadedInParts(t *testing.T) {
	const size, partSize = multipartOver + 1, minPartBytes
	sparse := filepath.Join(t.TempDir(), "large")
	if err := errors.Join(os.WriteFile(sparse, nil, 0o600), os.Truncate(sparse, size)); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		third    func(*partStore) route
		complete route
		aborted  bool
		says     string
	}{
		"a lost part is sent again": {third: func(s *partStore) route { return inTurn(drop, s.put) }},
		"a refused part ends the upload": {
			third: func(*partStore) route { return refuse(http.StatusForbidden, "", "expired") }, aborted: true, says: "storage upload failed",
		},
		"the file shrinks": {
			third: func(*partStore) route {
				return func(_ http.ResponseWriter, r *http.Request) {
					_ = os.Truncate(sparse, 2*partSize)
					_, _ = io.Copy(io.Discard, r.Body)
				}
			}, aborted: true, says: "ended before byte",
		},
		"the platform refuses to complete it": {
			third: func(s *partStore) route { return s.put }, complete: refuse(http.StatusConflict, "conflict", "changed"), aborted: true, says: "changed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.Truncate(sparse, size); err != nil {
				t.Fatal(err)
			}
			parts := &partStore{parts: map[string]int64{}}
			third := test.third(parts)
			store := objectStore(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/3" {
					third(w, r)
					return
				}
				parts.put(w, r)
			})
			complete := test.complete
			if complete == nil {
				complete = replyJSON(map[string]any{"path": "large"})
			}
			platform := newPlatform(t, map[string]route{
				"POST /volumes/data/uploads": func(w http.ResponseWriter, _ *http.Request) {
					var addresses []any
					for n := int64(0); n*partSize < size; n++ {
						addresses = append(addresses, map[string]any{
							"number": n + 1, "offset": n * partSize, "size_bytes": min(partSize, size-n*partSize), "url": fmt.Sprintf("%s/%d", store.URL, n+1),
						})
					}
					replyJSON(map[string]any{"upload_id": "u", "path": "large", "parts": addresses})(w, nil)
				},
				"POST /volumes/data/uploads/complete": complete,
				"POST /volumes/data/uploads/abort":    done,
			})
			err := Volume{Name: "data"}.Put(t.Context(), sparse, "")
			if aborts := len(platform.calls("POST /volumes/data/uploads/abort")); (aborts == 1) != test.aborted {
				t.Fatalf("aborted %d times after %v", aborts, err)
			}
			if test.says != "" {
				if err == nil || !strings.Contains(err.Error(), test.says) {
					t.Fatalf("got %v, want %q", err, test.says)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			sent := read[api.CompleteVolumeUploadRequest](t, platform.calls("POST /volumes/data/uploads/complete")[0].body)
			for n, part := range sent.Parts {
				if part.Number != n+1 || part.Etag != "etag/"+strconv.Itoa(n+1) {
					t.Fatalf("completed with %v", sent.Parts)
				}
			}
			if len(sent.Parts) != 5 || parts.parts["/1"] != partSize || parts.parts["/5"] != 1 {
				t.Fatalf("stored %v", parts.parts)
			}
		})
	}
}

func TestABuildContextHoldsWhatItsPatternsSelect(t *testing.T) {
	folder := t.TempDir()
	for _, name := range []string{"app/main.go", "app/deep/x.go", "README.md", "a[1].txt", ".git/config", "app/__pycache__/x.pyc"} {
		path := filepath.Join(folder, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(folder, "link")); err != nil {
		t.Fatal(err)
	}
	buildContext := func(include ...string) *Image { return &Image{Base: "debian", ContextDir: folder, Include: include} }
	var packed []byte
	store := objectStore(t, func(_ http.ResponseWriter, r *http.Request) { packed, _ = io.ReadAll(r.Body) })
	newPlatform(t, map[string]route{
		"POST /sources": func(w http.ResponseWriter, r *http.Request) {
			answer := map[string]any{"present": packed != nil}
			if packed == nil {
				answer["upload"] = map[string]any{"url": store.URL, "headers": map[string]string{}}
			}
			replyJSON(answer)(w, r)
		},
		"POST /images/verify": replyJSON(map[string]any{"image": map[string]any{"id": "img_1"}}),
	})
	for pattern, want := range map[string][]string{
		"app":       {"app/deep/x.go", "app/main.go"},
		"*.go":      {"app/deep/x.go", "app/main.go"},
		"a?p/m*":    {"app/main.go"},
		"[!a]*.md":  {"README.md"},
		"a[1].txt":  {"a[1].txt"},
		"README.md": {"README.md"},
		"gone":      nil,
		".git":      nil,
	} {
		packed = nil
		if _, err := buildContext(pattern).Verify(t.Context()); err != nil {
			t.Errorf("%s: %v", pattern, err)
			continue
		}
		archive, err := zip.NewReader(bytes.NewReader(packed), int64(len(packed)))
		if err != nil {
			t.Fatal(err)
		}
		var files []string
		for _, file := range archive.File {
			files = append(files, file.Name)
		}
		if !slices.Equal(files, want) {
			t.Errorf("%s selected %v, want %v", pattern, files, want)
		}
	}
	if _, err := buildContext().Verify(t.Context()); err == nil || !strings.Contains(err.Error(), "link is a symlink") {
		t.Errorf("a symlink gave %v", err)
	}
}
