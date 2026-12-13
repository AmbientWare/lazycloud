package storage_test

import (
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	. "github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

func TestDeleteWorkspaceStorageIsBoundedPerCall(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := storagetest.Config(t)
	cfg.DeleteChunk = 10
	pool := dbtest.New(t)
	s := NewStorage(pool, cfg, compute.NewCompute(pool, nil, compute.Config{}))
	ws := identity.WorkspaceID(uuid.New())
	prefix := fmt.Sprintf("workspaces/%s/", ws)
	putObjects(t, cfg.Bucket, prefix, int(cfg.DeleteChunk)+1)

	progress, err := s.DeleteWorkspaceStorage(ctx, slog.New(slog.DiscardHandler), ws)
	if err != nil || progress != DeletionMore {
		t.Fatalf("first call: %s err %v, want more objects left", progress, err)
	}
	if left := countObjects(t, cfg.Bucket, prefix); left != 1 {
		t.Fatalf("%d objects left after the first call, want 1", left)
	}
	if progress, err = s.DeleteWorkspaceStorage(ctx, slog.New(slog.DiscardHandler), ws); err != nil || progress != DeletionDone {
		t.Fatalf("second call: %s err %v, want done", progress, err)
	}
	if left := countObjects(t, cfg.Bucket, prefix); left != 0 {
		t.Fatalf("%d objects left", left)
	}
}
