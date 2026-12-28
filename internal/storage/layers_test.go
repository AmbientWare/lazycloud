package storage_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	. "github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestLayerDataUploadsInSignedParts(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	store := NewStorage(pool, storagetest.Config(t), compute.NewCompute(pool, nil, compute.Config{}))
	ctx := t.Context()
	data := make([]byte, LayerPartBytes+1234)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	index := []byte("index")
	id := uuid.New()
	uploadID, err := store.CreateLayerUpload(ctx, id, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	urls, err := store.PresignLayerUpload(ctx, id, uploadID, int64(len(data)), int64(len(index)), time.Minute)
	if err != nil || len(urls.DataParts) != 2 {
		t.Fatalf("want 2 parts, got %d %v", len(urls.DataParts), err)
	}
	if status, _ := send(t, urls.DataParts[1], append(bytes.Clone(data[LayerPartBytes:]), 0)); status != http.StatusForbidden {
		t.Fatalf("a part longer than signed answered %d", status)
	}
	if status, _ := send(t, urls.Index, []byte("a longer index")); status != http.StatusForbidden {
		t.Fatalf("an index longer than signed answered %d", status)
	}
	etags := make([]string, len(urls.DataParts))
	for n, part := range urls.DataParts {
		end := min(int64(n+1)*LayerPartBytes, int64(len(data)))
		status, etag := send(t, part, data[int64(n)*LayerPartBytes:end])
		if status != http.StatusOK {
			t.Fatalf("part %d answered %d", n+1, status)
		}
		etags[n] = etag
	}
	if status, _ := send(t, urls.Index, index); status != http.StatusOK {
		t.Fatalf("index answered %d", status)
	}
	if err := store.CompleteLayerUpload(ctx, id, uploadID, etags); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteLayerUpload(ctx, id, uploadID, etags); !errors.Is(err, ErrNotFound) {
		t.Fatalf("completing again: %v", err)
	}
	if size, err := store.LayerSize(ctx, id, LayerData); err != nil || size != int64(len(data)) {
		t.Fatalf("stored %d bytes, want %d: %v", size, len(data), err)
	}
	read, _, err := store.LayerReadURL(ctx, id, LayerData, "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, got, _ := testkit.Get(t, read, nil); !bytes.Equal(got, data) {
		t.Fatal("the data reads back other bytes")
	}

	aborted := uuid.New()
	uploadID, err = store.CreateLayerUpload(ctx, aborted, 10)
	if err != nil {
		t.Fatal(err)
	}
	urls, err = store.PresignLayerUpload(ctx, aborted, uploadID, 10, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := send(t, urls.DataParts[0], make([]byte, 10)); status != http.StatusOK {
		t.Fatalf("part answered %d", status)
	}
	if err := store.AbortLayerUpload(ctx, aborted, uploadID); err != nil {
		t.Fatal(err)
	}
	if err := store.AbortLayerUpload(ctx, aborted, uploadID); err != nil {
		t.Fatalf("aborting again: %v", err)
	}
	if status, _ := send(t, urls.DataParts[0], make([]byte, 10)); status == http.StatusOK {
		t.Fatal("an aborted upload took a part")
	}
	if _, err := store.LayerSize(ctx, aborted, LayerData); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an aborted upload stored data: %v", err)
	}

	empty := uuid.New()
	uploadID, err = store.CreateLayerUpload(ctx, empty, 0)
	if err != nil {
		t.Fatal(err)
	}
	urls, err = store.PresignLayerUpload(ctx, empty, uploadID, 0, 1, time.Minute)
	if err != nil || len(urls.DataParts) != 0 {
		t.Fatalf("an empty layer has %d parts: %v", len(urls.DataParts), err)
	}
	if err := store.CompleteLayerUpload(ctx, empty, uploadID, nil); err != nil {
		t.Fatal(err)
	}
	if size, err := store.LayerSize(ctx, empty, LayerData); err != nil || size != 0 {
		t.Fatalf("an empty layer stored %d bytes: %v", size, err)
	}
}
