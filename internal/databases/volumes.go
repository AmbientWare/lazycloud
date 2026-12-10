package databases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const volumeUsageFresh = 2 * time.Minute

// setVolumeAutoGrow returns the limit the update sets, which billing admits
// as the volume's size, and 0 when it sets none.
func (d *Databases) setVolumeAutoGrow(ctx context.Context, q *Queries, row LockDatabaseRow, req UpdateRequest, volume int32) (int32, error) {
	limit, err := q.VolumeAutoGrowLimit(ctx, row.ID)
	if err != nil {
		return 0, fmt.Errorf("read the volume's limit: %w", err)
	}
	if req.VolumeAutoGrow == nil && req.VolumeAutoGrowLimitGiB == nil {
		if limit != nil && *limit < volume {
			return 0, apitypes.Invalid("the volume grows by itself to %d GiB at most; raise that limit to grow it to %d GiB", *limit, volume)
		}
		return 0, nil
	}
	if row.BlockVolumeID == nil {
		return 0, apitypes.Invalid("a cache keeps no data and has no volume")
	}
	off := req.VolumeAutoGrow != nil && !*req.VolumeAutoGrow
	if req.VolumeAutoGrowLimitGiB != nil {
		limit = req.VolumeAutoGrowLimitGiB
	}
	switch {
	case off && req.VolumeAutoGrowLimitGiB != nil:
		return 0, apitypes.Invalid("volume_auto_grow_limit_gib turns growth on; send it or volume_auto_grow false, not both")
	case off:
		limit = nil
	case limit == nil:
		return 0, apitypes.Invalid("a volume that grows by itself needs volume_auto_grow_limit_gib")
	case *limit < volume || *limit > d.config.MaxVolumeGiB:
		return 0, apitypes.Invalid("a volume grows by itself to between its size of %d GiB and %d GiB", volume, d.config.MaxVolumeGiB)
	}
	if err := q.SetVolumeAutoGrowLimit(ctx, SetVolumeAutoGrowLimitParams{ID: row.ID, LimitGib: limit}); err != nil {
		return 0, fmt.Errorf("keep the volume's limit: %w", err)
	}
	if limit == nil || req.VolumeAutoGrowLimitGiB == nil {
		return 0, nil
	}
	return *limit, nil
}

func (d *Databases) GrowFullVolumes(ctx context.Context, logger *slog.Logger) (Pass, error) {
	var out Pass
	var after uuid.UUID
	for ctx.Err() == nil {
		full, err := d.queries.DatabasesWithFullVolumes(ctx, d.fullVolumes(after, nil))
		if err != nil {
			return out, fmt.Errorf("read databases with full volumes: %w", err)
		}
		for _, row := range full {
			grown, err := d.growFullVolume(ctx, identity.WorkspaceID(row.WorkspaceID), ID(row.ID))
			switch {
			case err == nil && grown:
				out.Requested++
			case err == nil || errors.Is(err, ErrNotFound) || apitypes.CodeOf(err) == apitypes.LimitReached:
			case ctx.Err() != nil:
				return out, ctx.Err()
			default:
				logger.WarnContext(ctx, "growing a database's full volume failed", "database", row.ID.String(), "error", err)
			}
		}
		if len(full) < passBatch {
			break
		}
		after = full[len(full)-1].ID
	}
	return out, ctx.Err()
}

func (d *Databases) fullVolumes(after uuid.UUID, only *uuid.UUID) DatabasesWithFullVolumesParams {
	rule := d.config.AutoGrow
	return DatabasesWithFullVolumesParams{
		After: after, DatabaseID: only, WaitSeconds: rule.Wait.Seconds(), FreshSeconds: volumeUsageFresh.Seconds(),
		AtPercent: rule.AtPercent, MaxRows: passBatch,
	}
}

func (d *Databases) growFullVolume(ctx context.Context, workspace identity.WorkspaceID, id ID) (bool, error) {
	grown := false
	err := d.change(ctx, workspace, id, "grow the full volume of", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		full, err := q.DatabasesWithFullVolumes(ctx, d.fullVolumes(uuid.Nil, &row.ID))
		if err != nil {
			return fmt.Errorf("read whether the volume is full: %w", err)
		}
		if len(full) == 0 {
			return nil
		}
		size, limit := full[0].TargetGib, full[0].LimitGib
		rule := d.config.AutoGrow
		step := max(rule.StepMinGiB, (size*rule.StepPercent+99)/100)
		grown = true
		return d.update(ctx, tx, q, row, UpdateRequest{VolumeGiB: new(min(limit, size+step))})
	})
	return grown, err
}
