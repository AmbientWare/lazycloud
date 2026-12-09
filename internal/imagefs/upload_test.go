package imagefs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func convertedFile(t *testing.T, data []byte, index string) *ConvertedFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return &ConvertedFile{Path: path, DataBytes: int64(len(data)), Index: []byte(index)}
}

func once(_ context.Context, fn func() error) error { return fn() }

func TestUploadStoresTheIndexAfterEveryPart(t *testing.T) {
	t.Parallel()
	const parts, partBytes = 10, 1000
	data := bytes.Repeat([]byte("0123456789"), parts*partBytes/10-5)
	upload := func(t *testing.T, refusedPart string) ([]string, map[string][]byte, error) {
		refused := refusingStore(t)
		var mu sync.Mutex
		stored := map[string][]byte{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path == refusedPart {
				refused.Config.Handler.ServeHTTP(w, r)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if r.URL.Path == "/index" && len(stored) != parts {
				t.Errorf("the index went up with %d of %d parts stored", len(stored), parts)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			stored[r.URL.Path] = body
			w.Header().Set("ETag", `"`+r.URL.Path+`"`)
		}))
		t.Cleanup(server.Close)
		urls := make([]string, parts)
		for n := range urls {
			urls[n] = server.URL + "/part/" + strconv.Itoa(n)
		}
		etags, err := convertedFile(t, data, "index").Upload(t.Context(), server.Client(), urls, partBytes, server.URL+"/index", once)
		mu.Lock()
		defer mu.Unlock()
		return etags, maps.Clone(stored), err
	}

	etags, stored, err := upload(t, "")
	if err != nil {
		t.Fatal(err)
	}
	var joined []byte
	for n, etag := range etags {
		path := "/part/" + strconv.Itoa(n)
		if etag != `"`+path+`"` {
			t.Fatalf("part %d has ETag %s", n, etag)
		}
		joined = append(joined, stored[path]...)
	}
	if !bytes.Equal(joined, data) || string(stored["/index"]) != "index" {
		t.Fatal("the stored parts are not the data, or the index is missing")
	}

	var refused *StatusError
	if _, stored, err = upload(t, "/part/2"); !errors.As(err, &refused) {
		t.Fatalf("a refused part gave %v, want the store's refusal", err)
	}
	if _, ok := stored["/index"]; ok {
		t.Fatal("the index went up after a part failed")
	}
}
