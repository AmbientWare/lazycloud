package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// DeletionProgress is how far DeleteWorkspaceStorage got: DeletionDone
// once nothing of the workspace's storage is left, otherwise when to call
// it again.
type DeletionProgress string

const (
	DeletionDone DeletionProgress = "done"
	// DeletionMore: a chunk went; call again at once.
	DeletionMore DeletionProgress = "more"
	// DeletionWaiting: block storage is deleting; call again later.
	DeletionWaiting DeletionProgress = "waiting"
)

func (s *Storage) DeleteWorkspaceStorage(ctx context.Context, logger *slog.Logger, workspace identity.WorkspaceID) (DeletionProgress, error) {
	steps := []func(context.Context, *slog.Logger, identity.WorkspaceID) (DeletionProgress, error){
		s.deleteWorkspaceBlockStorage, s.deleteWorkspaceObjects, s.deleteWorkspaceBucket,
	}
	for _, step := range steps {
		if progress, err := step(ctx, logger, workspace); err != nil || progress != DeletionDone {
			return progress, err
		}
	}
	return DeletionDone, nil
}

func (s *Storage) deleteWorkspaceObjects(ctx context.Context, _ *slog.Logger, workspace identity.WorkspaceID) (DeletionProgress, error) {
	empty, err := s.deletePrefixChunk(ctx, s.platform, fmt.Sprintf("workspaces/%s/", workspace))
	switch {
	case err != nil:
		return "", fmt.Errorf("delete workspace objects: %w", err)
	case !empty:
		return DeletionMore, nil
	}
	return DeletionDone, nil
}

func (s *Storage) deleteWorkspaceBucket(ctx context.Context, logger *slog.Logger, workspace identity.WorkspaceID) (DeletionProgress, error) {
	row, err := s.queries.WorkspaceBucket(ctx, uuid.UUID(workspace))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("read workspace bucket: %w", err)
	}
	if row.Bucket == nil || row.Region == nil {
		return DeletionDone, nil
	}
	gone, err := s.deleteBucket(ctx, *row.Bucket, *row.Region, row.ConnectionID)
	switch {
	case revokedConnection(row.ConnectionID, err):
		logger.WarnContext(ctx, "the workspace's bucket stays in the connected AWS account, which no longer authorizes the platform",
			"workspace", workspace.String(), "bucket", *row.Bucket, "connection", row.ConnectionID.String(), "error", err)
	case err != nil:
		return "", err
	case !gone:
		return DeletionMore, nil
	}
	if err := s.queries.DeleteWorkspaceBucket(ctx, uuid.UUID(workspace)); err != nil {
		return "", fmt.Errorf("forget workspace bucket: %w", err)
	}
	return DeletionDone, nil
}

// revokedConnection reports whether err is the refusal of a connected
// account that no longer authorizes the platform.
func revokedConnection(connection *uuid.UUID, err error) bool {
	return connection != nil && apitypes.CodeOf(err) == apitypes.Conflict
}

func (s *Storage) deleteWorkspaceBlockStorage(ctx context.Context, logger *slog.Logger, workspace identity.WorkspaceID) (DeletionProgress, error) {
	id := uuid.UUID(workspace)
	remaining := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		rows, err := q.WorkspaceBlockStorage(ctx, id)
		if err != nil || rows == 0 {
			return err
		}
		remaining = true
		if _, err := q.RequestWorkspaceBlockVolumeDeletes(ctx, RequestWorkspaceBlockVolumeDeletesParams{WorkspaceID: id}); err != nil {
			return err
		}
		if _, err := q.MarkWorkspaceBlockVolumeSnapshotsDeleting(ctx, MarkWorkspaceBlockVolumeSnapshotsDeletingParams{WorkspaceID: id}); err != nil {
			return err
		}
		return database.Notify(ctx, tx, database.ChannelBlockVolume, id.String())
	})
	if err != nil {
		return "", fmt.Errorf("delete workspace block storage: %w", err)
	}
	if !remaining {
		return DeletionDone, nil
	}
	if err := s.abandonUnreachableBlockStorage(ctx, logger, workspace); err != nil {
		return "", err
	}
	used, err := s.queries.WorkspaceBlockVolumesInUse(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read workspace block volumes in use: %w", err)
	}
	for _, v := range used {
		logger.WarnContext(ctx, "a block volume holds the workspace's deletion until its database is marked deleted",
			"workspace", workspace.String(), "volume", v.ID.String(), "database", v.DatabaseID.String())
	}
	stuck, err := s.queries.WorkspaceBlockVolumeFailures(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read workspace block volume failures: %w", err)
	}
	for _, v := range stuck {
		logger.WarnContext(ctx, "a block volume holds the workspace's deletion", "workspace", workspace.String(),
			"volume", v.ID.String(), "state", v.State, "code", pick.Value(v.FailureCode), "reason", pick.Value(v.FailureMessage))
	}
	return DeletionWaiting, nil
}

func (s *Storage) abandonUnreachableBlockStorage(ctx context.Context, logger *slog.Logger, workspace identity.WorkspaceID) error {
	id := uuid.UUID(workspace)
	connections, err := s.queries.WorkspaceBlockStorageConnections(ctx, id)
	if err != nil {
		return fmt.Errorf("read the workspace's block storage accounts: %w", err)
	}
	for _, connection := range connections {
		_, refusal := s.connectedAccount(ctx, connection)
		if !revokedConnection(&connection, refusal) {
			if refusal != nil {
				return refusal
			}
			continue
		}
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			q := s.queries.WithTx(tx)
			volumes, err := q.AbandonWorkspaceBlockVolumes(ctx, AbandonWorkspaceBlockVolumesParams{WorkspaceID: id, ConnectionID: connection})
			if err != nil {
				return fmt.Errorf("forget block volumes: %w", err)
			}
			snapshots, err := q.AbandonWorkspaceBlockVolumeSnapshots(ctx, AbandonWorkspaceBlockVolumeSnapshotsParams{WorkspaceID: id, ConnectionID: connection})
			if err != nil {
				return fmt.Errorf("forget block volume snapshots: %w", err)
			}
			const stays = " stays in the connected AWS account, which no longer authorizes the platform"
			for _, v := range volumes {
				logger.WarnContext(ctx, "the workspace's block volume"+stays, "workspace", workspace.String(), "volume", v.ID.String(),
					"ec2_volume", pick.Value(v.Ec2VolumeID), "region", pick.Value(v.Region), "connection", connection.String(), "error", refusal)
			}
			for _, b := range snapshots {
				logger.WarnContext(ctx, "the workspace's block volume snapshot"+stays, "workspace", workspace.String(), "snapshot", b.ID.String(),
					"ec2_snapshot", pick.Value(b.Ec2SnapshotID), "region", b.Region, "connection", connection.String(), "error", refusal)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("abandon block storage of connection %s: %w", connection, err)
		}
	}
	return nil
}

func (s *Storage) deleteBucket(ctx context.Context, bucket, region string, connection *uuid.UUID) (bool, error) {
	store, err := s.storeOf(ctx, bucket, region, connection)
	if err != nil {
		return false, err
	}
	if empty, err := s.deletePrefixChunk(ctx, store, ""); err != nil || !empty {
		if err != nil {
			return false, fmt.Errorf("empty workspace bucket %s: %w", store.name, err)
		}
		return false, nil
	}
	_, err = store.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(store.name)})
	var api smithy.APIError
	switch {
	case errors.As(err, &api) && api.ErrorCode() == "BucketNotEmpty":
		return false, nil
	case errors.As(err, &api) && api.ErrorCode() == "NoSuchBucket":
	case err != nil:
		return false, fmt.Errorf("delete workspace bucket %s: %w", store.name, err)
	}
	return true, nil
}
