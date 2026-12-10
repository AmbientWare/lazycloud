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

// volumeUsageFresh is how old a node's report of its volume may be to grow
// the volume on; a node reports several times in it.
const volumeUsageFresh = 2 * time.Minute

// setVolumeAutoGrow keeps the limit a volume grows to by itself, which is
// never below the size volume the same update leaves it at.
func (d *Databases) setVolumeAutoGrow(ctx context.Context, q *Queries, row LockDatabaseRow, req UpdateRequest, volume int32) error {
	growth, err := q.VolumeGrowth(ctx, row.ID)
	if err != nil {
		return fmt.Errorf("read the volume's growth: %w", err)
	}
	limit := growth.VolumeAutoGrowLimitGib
	on := limit != nil
	if req.VolumeAutoGrow == nil && req.VolumeAutoGrowLimitGiB == nil {
		if on && *limit < volume {
			return apitypes.Invalid("the volume grows by itself to %d GiB at most; raise that limit to grow it to %d GiB", *limit, volume)
		}
		return nil
	}
	if row.BlockVolumeID == nil {
		return apitypes.Invalid("a cache keeps no data and has no volume")
	}
	if req.VolumeAutoGrow != nil {
		on = *req.VolumeAutoGrow
	}
	if req.VolumeAutoGrowLimitGiB != nil {
		limit = req.VolumeAutoGrowLimitGiB
	}
	switch {
	case !on:
		limit = nil
	case limit == nil:
		return apitypes.Invalid("a volume that grows by itself needs volume_auto_grow_limit_gib")
	case *limit < volume || *limit > d.config.MaxVolumeGiB:
		return apitypes.Invalid("a volume grows by itself to between its size of %d GiB and %d GiB", volume, d.config.MaxVolumeGiB)
	}
	if err := q.SetVolumeAutoGrowLimit(ctx, SetVolumeAutoGrowLimitParams{ID: row.ID, LimitGib: limit}); err != nil {
		return fmt.Errorf("keep the volume's limit: %w", err)
	}
	return nil
}

// GrowFullVolumes grows each volume that grows by itself and that a node
// reports full, one step toward its limit. A database billing refuses to
// grow keeps its size and is tried again on the next pass.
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
			case err == nil || errors.Is(err, ErrNotFound):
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

// growFullVolume asks again under the database's lock, so two passes at once
// grow a volume one step.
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
		growth, err := q.VolumeGrowth(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("read the volume's growth: %w", err)
		}
		c, err := d.cluster(ctx, q, row)
		if err != nil {
			return err
		}
		size, limit := c.primary.VolumeTargetGib, growth.VolumeAutoGrowLimitGib
		if limit == nil || size >= *limit {
			return nil
		}
		rule := d.config.AutoGrow
		step := max(rule.StepMinGiB, (size*rule.StepPercent+99)/100)
		grown = true
		return d.update(ctx, tx, q, row, UpdateRequest{VolumeGiB: new(min(*limit, size+step))})
	})
	return grown, err
}
