package storage

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const unfundedArtifactBatch = 1000

// DeleteUnfunded deletes the workspace's stored data after its owner's
// account stayed without credit through the retention period: volumes and
// disks no container uses are marked deleting for the sweep, block volumes
// whose database is deleted and every backup are handed to the block volume
// pass, and artifacts go now. Block volumes and backups in a connected AWS
// account stay: the warning its owner got says those are not affected. It
// returns how many items it deleted.
func (s *Storage) DeleteUnfunded(ctx context.Context, workspace identity.WorkspaceID) (int, error) {
	block, err := s.deleteUnfundedBlockStorage(ctx, workspace)
	if err != nil {
		return 0, err
	}
	volumes, err := s.queries.MarkWorkspaceVolumesDeleting(ctx, uuid.UUID(workspace))
	if err != nil {
		return 0, fmt.Errorf("delete volumes: %w", err)
	}
	disks, err := s.queries.MarkWorkspaceDisksDeleting(ctx, uuid.UUID(workspace))
	if err != nil {
		return 0, fmt.Errorf("delete disks: %w", err)
	}
	ids, err := s.queries.WorkspaceArtifacts(ctx, WorkspaceArtifactsParams{WorkspaceID: uuid.UUID(workspace), RowLimit: unfundedArtifactBatch})
	if err != nil {
		return 0, fmt.Errorf("list artifacts: %w", err)
	}
	deleted, err := s.DeleteArtifacts(ctx, workspace, ids)
	if err != nil {
		return 0, err
	}
	return int(volumes+disks+block) + len(deleted), nil
}

func (s *Storage) deleteUnfundedBlockStorage(ctx context.Context, workspace identity.WorkspaceID) (int64, error) {
	var marked int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		volumes, err := q.RequestWorkspaceBlockVolumeDeletes(ctx, RequestWorkspaceBlockVolumeDeletesParams{WorkspaceID: uuid.UUID(workspace), PlatformOnly: true})
		if err != nil {
			return err
		}
		backups, err := q.MarkWorkspaceBlockVolumeSnapshotsDeleting(ctx, MarkWorkspaceBlockVolumeSnapshotsDeletingParams{WorkspaceID: uuid.UUID(workspace), PlatformOnly: true})
		if err != nil {
			return err
		}
		if marked = volumes + backups; marked == 0 {
			return nil
		}
		return database.Notify(ctx, tx, database.ChannelBlockVolume, workspace.String())
	})
	if err != nil {
		return 0, fmt.Errorf("delete block storage: %w", err)
	}
	return marked, nil
}
