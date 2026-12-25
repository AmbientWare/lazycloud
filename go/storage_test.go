package lazycloud

import (
	"archive/zip"
	"bytes"
	"encoding/json"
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

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// objectStore is what presigned URLs lead to. It fails the test when a
// request carries the platform's token.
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

func TestQueueAndMapValuesAreJSONInEveryLanguage(t *testing.T) {
	var stored []byte
	platform := newPlatform(t, map[string]route{
		"POST /queues/jobs/messages": func(w http.ResponseWriter, r *http.Request) {
			var request api.PutQueueMessagesRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			stored = request.Messages[0]
			done(w, r)
		},
		"GET /queues/jobs/head":     func(w http.ResponseWriter, r *http.Request) { replyJSON(map[string]any{"message": stored})(w, r) },
		"POST /queues/jobs/pop":     replyJSON(map[string]any{}),
		"PUT /maps/m/entries/{key}": replyJSON(map[string]any{"revision": "1"}),
		"GET /maps/m/entries/a%2Fb": replyJSON(map[string]any{"key": "a/b", "value": []byte(`{"a":1,"b":2}`)}),
	})
	queue := Queue[addInput]{Name: "jobs"}
	if err := queue.Put(t.Context(), addInput{A: 1, B: 2}); err != nil || string(stored) != `{"a":1,"b":2}` {
		t.Fatalf("stored %s, %v", stored, err)
	}
	if value, ok, err := queue.Peek(t.Context()); err != nil || !ok || value.B != 2 {
		t.Fatalf("peeked %v %v %v", value, ok, err)
	}
	if _, ok, err := queue.Pop(t.Context()); err != nil || ok {
		t.Fatalf("an empty queue gave %v %v", ok, err)
	}
	if _, _, err := (Queue[int]{Name: "jobs"}).Peek(t.Context()); err == nil {
		t.Fatal("an object was read as a number")
	}

	settings := Map[addInput]{Name: "m"}
	if value, ok, err := settings.Get(t.Context(), "a/b"); err != nil || !ok || value.A != 1 {
		t.Fatalf("got %v %v %v", value, ok, err)
	}
	if _, ok, err := settings.Get(t.Context(), "gone"); err != nil || ok {
		t.Fatalf("a missing key gave %v %v", ok, err)
	}
	if err := settings.SetTTL(t.Context(), "k", addInput{}, 1); err != nil {
		t.Fatal(err)
	}
	if sent := read[api.SetMapEntryRequest](t, platform.calls("PUT /maps/m/entries/k")[0].body); sent.TtlSeconds == nil || *sent.TtlSeconds != 1 {
		t.Fatal("a ttl under a second must not mean forever")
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
	if request := read[api.PresignVolumeFileRequest](t, asked[0].body); request.Method != PresignPut || request.Path != "dir/a.txt" {
		t.Fatalf("asked for %+v", request)
	}
	for _, outside := range []string{"/etc/passwd", "../a", "a/../../b"} {
		if err := volume.WriteText(t.Context(), outside, ""); err == nil {
			t.Errorf("%s was written", outside)
		}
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

// partStore keeps the parts of one multipart upload.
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

func TestAnArtifactBelongsToItsTask(t *testing.T) {
	var saved []byte
	store := objectStore(t, func(w http.ResponseWriter, r *http.Request) {
		saved, _ = io.ReadAll(r.Body)
		w.Header().Set("ETag", "e")
	})
	folder := t.TempDir()
	if err := errors.Join(os.Mkdir(filepath.Join(folder, "sub"), 0o700), os.WriteFile(filepath.Join(folder, "sub", "run.sh"), []byte("echo"), 0o700)); err != nil {
		t.Fatal(err)
	}
	platform := newPlatform(t, map[string]route{
		"POST /artifacts": func(w http.ResponseWriter, r *http.Request) {
			var request api.CreateArtifactRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			replyJSON(map[string]any{
				"artifact": map[string]any{"id": taskNumber(5)},
				"upload":   map[string]any{"parts": []any{map[string]any{"number": 1, "size_bytes": request.SizeBytes, "url": store.URL}}},
			})(w, r)
		},
		"POST /artifacts/{id}/complete": replyJSON(map[string]any{}),
		"POST /artifacts/delete":        replyJSON(map[string]any{"deleted": []uuid.UUID{}}),
	})
	if _, err := (Artifact{Path: folder}).Save(t.Context()); err == nil {
		t.Fatal("an artifact was saved without a task")
	}
	ctx := inTask(t.Context(), taskNumber(1))
	kept, err := Artifact{Path: folder}.Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	created := read[api.CreateArtifactRequest](t, platform.calls("POST /artifacts")[0].body)
	if created.TaskId != taskNumber(1) || created.Filename != filepath.Base(folder)+".zip" {
		t.Fatalf("created %+v", created)
	}
	packed, err := zip.NewReader(bytes.NewReader(saved), int64(len(saved)))
	if err != nil || len(packed.File) != 1 || packed.File[0].Name != "sub/run.sh" || packed.File[0].Mode().Perm() != 0o700 {
		t.Fatalf("packed %v, %v", packed, err)
	}
	var missing *ArtifactNotFoundError
	if err := kept.Delete(ctx); !errors.As(err, &missing) {
		t.Fatalf("deleting a missing artifact gave %v", err)
	}
	if _, err := (Artifact{Reader: strings.NewReader("text"), Name: "notes.txt"}).Save(ctx); err != nil || string(saved) != "text" {
		t.Fatalf("saved %q, %v", saved, err)
	}
}

func TestABuildContextHoldsWhatItsPatternsSelect(t *testing.T) {
	t.Parallel()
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
		if files, err := contextFiles(folder, []string{pattern}); err != nil || !slices.Equal(files, want) {
			t.Errorf("%s selected %v, %v, want %v", pattern, files, err, want)
		}
	}
	if _, err := contextFiles(folder, nil); err == nil || !strings.Contains(err.Error(), "link is a symlink") {
		t.Errorf("a symlink gave %v", err)
	}
}
