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

// DeleteWorkspaceStorage asks for the workspace's block volumes, their
// snapshots to be deleted, and reports not empty until EC2 confirmed each
// and its row is gone. It then
// deletes up to Config.DeleteChunk of the workspace's
// objects, with their multipart uploads: first those under its prefix of
// the platform bucket, then those in its workspace bucket, in the platform
// store or its connected account. Once that bucket is empty it deletes the
// bucket and its row. It reports whether everything is gone; the caller
// repeats until it is, then removes the workspace's rows. When
// the platform can no longer act in a connected account, because it has
// no active authorization or refuses the role, the bucket, block volumes
// and snapshots there stay for the customer to delete and only their rows
// go.
func (s *Storage) DeleteWorkspaceStorage(ctx context.Context, logger *slog.Logger, workspace identity.WorkspaceID) (bool, error) {
	remaining, err := s.deleteWorkspaceBlockStorage(ctx, logger, workspace)
	if err != nil || remaining {
		return false, err
	}
	empty, err := s.deletePrefixChunk(ctx, s.platform, fmt.Sprintf("workspaces/%s/", workspace))
	if err != nil {
		return false, fmt.Errorf("delete workspace objects: %w", err)
	}
	if !empty {
		return false, nil
	}
	row, err := s.queries.WorkspaceBucket(ctx, uuid.UUID(workspace))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("read workspace bucket: %w", err)
	}
	if row.Bucket == nil || row.Region == nil {
		return true, nil
	}
	empty, err = s.deleteWorkspaceBucket(ctx, *row.Bucket, *row.Region, row.ConnectionID)
	if row.ConnectionID != nil && apitypes.CodeOf(err) == apitypes.Conflict {
		logger.WarnContext(ctx, "the workspace's bucket stays in the connected AWS account, which no longer authorizes the platform",
			"workspace", workspace.String(), "bucket", *row.Bucket, "connection", row.ConnectionID.String(), "error", err)
	} else if err != nil || !empty {
		return false, err
	}
	if err := s.queries.DeleteWorkspaceBucket(ctx, uuid.UUID(workspace)); err != nil {
		return false, fmt.Errorf("forget workspace bucket: %w", err)
	}
	return true, nil
}

func (s *Storage) deleteWorkspaceBlockStorage(ctx context.Context, logger *slog.Logger, workspace identity.WorkspaceID) (remaining bool, err error) {
	id := uuid.UUID(workspace)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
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
		return false, fmt.Errorf("delete workspace block storage: %w", err)
	}
	if !remaining {
		return false, nil
	}
	if err := s.abandonUnreachableBlockStorage(ctx, logger, workspace); err != nil {
		return false, err
	}
	used, err := s.queries.WorkspaceBlockVolumesInUse(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read workspace block volumes in use: %w", err)
	}
	for _, v := range used {
		logger.WarnContext(ctx, "a block volume holds the workspace's deletion until its database is marked deleted",
			"workspace", workspace.String(), "volume", v.ID.String(), "database", v.DatabaseID.String())
	}
	stuck, err := s.queries.WorkspaceBlockVolumeFailures(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read workspace block volume failures: %w", err)
	}
	for _, v := range stuck {
		logger.WarnContext(ctx, "a block volume holds the workspace's deletion", "workspace", workspace.String(),
			"volume", v.ID.String(), "state", v.State, "code", pick.Value(v.FailureCode), "reason", pick.Value(v.FailureMessage))
	}
	return true, nil
}

func (s *Storage) abandonUnreachableBlockStorage(ctx context.Context, logger *slog.Logger, workspace identity.WorkspaceID) error {
	id := uuid.UUID(workspace)
	connections, err := s.queries.WorkspaceBlockStorageConnections(ctx, id)
	if err != nil {
		return fmt.Errorf("read the workspace's block storage accounts: %w", err)
	}
	for _, connection := range connections {
		_, refusal := s.connectedAccount(ctx, connection)
		if apitypes.CodeOf(refusal) != apitypes.Conflict {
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

func (s *Storage) deleteWorkspaceBucket(ctx context.Context, bucket, region string, connection *uuid.UUID) (bool, error) {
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
