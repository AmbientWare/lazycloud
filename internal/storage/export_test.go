package storage

import (
	"context"
	"time"

	"github.com/AmbientWare/lazycloud/internal/identity"
)

func SetOrphanAge(s *Storage, age time.Duration) { s.orphanAge = age }

func CreateWorkspaceBucket(ctx context.Context, s *Storage, workspace identity.WorkspaceID) (string, string, error) {
	store, err := s.createWorkspaceBucket(ctx, workspace, nil)
	return store.name, store.region, err
}
