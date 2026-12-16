package compute

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

type guardWindow struct{ start, end time.Time }

func (w guardWindow) open(now time.Time) bool { return now.Before(w.end) }

func latestWindow(now time.Time, startMinute, endMinute int) guardWindow {
	const day = 24 * time.Hour
	midnight := now.UTC().Truncate(day)
	start, end := midnight.Add(time.Duration(startMinute)*time.Minute), midnight.Add(time.Duration(endMinute)*time.Minute)
	if !end.After(start) {
		end = end.Add(day)
	}
	if start.After(now) {
		start, end = start.Add(-day), end.Add(-day)
	}
	return guardWindow{start: start, end: end}
}

func (c *Compute) readGuard(ctx context.Context) (FleetGuardRow, apitypes.FleetGuard, error) {
	row, err := c.queries.FleetGuard(ctx)
	if err != nil {
		return row, apitypes.FleetGuard{}, fmt.Errorf("read the fleet guard: %w", err)
	}
	g := apitypes.FleetGuard{
		Settings: apitypes.FleetGuardSettings{
			Enabled: row.Enabled, LimitMicros: row.LimitMicros, StartMinuteUtc: int(row.StartMinuteUtc), EndMinuteUtc: int(row.EndMinuteUtc),
		},
		StoppedAt: row.StoppedAt, StoppedMicros: row.StoppedMicros,
	}
	if !row.Enabled {
		return row, g, nil
	}
	window := latestWindow(row.Now, g.Settings.StartMinuteUtc, g.Settings.EndMinuteUtc)
	if !window.open(row.Now) {
		return row, g, nil
	}
	spend, err := c.fleetSpendSince(ctx, pick.Later(window.start, row.CountedFrom))
	if err != nil {
		return row, apitypes.FleetGuard{}, err
	}
	g.WindowMicros = &spend.WindowMicros
	return row, g, nil
}

// FleetGuard is the limit on what the platform fleet may cost during a daily
// window, and the emergency stop. While stopped, billing admits no work to
// the platform fleet, the scheduler stops what runs there and the planner
// lets its hosts go; databases keep running. Only an administrator resumes.
func (c *Compute) FleetGuard(ctx context.Context) (apitypes.FleetGuard, error) {
	_, g, err := c.readGuard(ctx)
	return g, err
}

// SetFleetGuard replaces the limit's settings. Turning the limit on counts
// cost from then; a stopped platform stays stopped.
func (c *Compute) SetFleetGuard(ctx context.Context, s apitypes.FleetGuardSettings) error {
	if s.Enabled && s.LimitMicros == nil {
		return apitypes.Invalid("set a spend limit before turning it on")
	}
	if err := c.queries.SetFleetGuard(ctx, SetFleetGuardParams{
		Enabled: s.Enabled, LimitMicros: s.LimitMicros,
		StartMinuteUtc: arith.ClampInt32(s.StartMinuteUtc), EndMinuteUtc: arith.ClampInt32(s.EndMinuteUtc),
	}); err != nil {
		return fmt.Errorf("set the fleet guard: %w", err)
	}
	return nil
}

func (c *Compute) StopFleet(ctx context.Context) error {
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := c.queries.WithTx(tx).StopFleet(ctx); err != nil {
			return err
		}
		return database.Notify(ctx, tx, ChannelCompute, "")
	})
	if err != nil {
		return fmt.Errorf("stop the fleet: %w", err)
	}
	return nil
}

// ResumeFleet lets the platform fleet take work again and counts the
// window's cost from now.
func (c *Compute) ResumeFleet(ctx context.Context) error {
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		resumed, err := c.queries.WithTx(tx).ResumeFleet(ctx)
		if err != nil || resumed == 0 {
			return err
		}
		if err := database.Notify(ctx, tx, ChannelCompute, ""); err != nil {
			return err
		}
		return database.Notify(ctx, tx, database.ChannelExecution, "")
	})
	if err != nil {
		return fmt.Errorf("resume the fleet: %w", err)
	}
	return nil
}

// GuardFleet stops the platform and emails the administrators once the open
// window's cost reaches the limit. It reports whether the platform is
// stopped.
func (c *Compute) GuardFleet(ctx context.Context) (bool, error) {
	row, g, err := c.readGuard(ctx)
	if err != nil || row.StoppedAt != nil {
		return row.StoppedAt != nil, err
	}
	if g.WindowMicros == nil || *g.WindowMicros < *row.LimitMicros {
		return false, nil
	}
	tripped := false
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		rows, err := c.queries.WithTx(tx).TripFleetGuardIfUnchanged(ctx, TripFleetGuardIfUnchangedParams{
			SpentMicros: *g.WindowMicros, LimitMicros: *row.LimitMicros, CountedFrom: row.CountedFrom,
			StartMinuteUtc: row.StartMinuteUtc, EndMinuteUtc: row.EndMinuteUtc,
		})
		if err != nil || rows == 0 {
			return err
		}
		tripped = true
		if err := notifications.EnqueueAdminAlert(ctx, tx, notifications.Alert{
			Subject: "LazyCloud is stopped: fleet spend reached your limit",
			Facts: []notifications.Fact{
				{Label: "Spent", Value: notifications.Dollars(*g.WindowMicros)},
				{Label: "Limit", Value: notifications.Dollars(*row.LimitMicros)},
				{Label: "Window", Value: fmt.Sprintf("%02d:%02d to %02d:%02d UTC", row.StartMinuteUtc/60, row.StartMinuteUtc%60, row.EndMinuteUtc/60, row.EndMinuteUtc%60)},
			},
			Message: "Customer work on the platform fleet is stopping and new work is refused. Databases keep running.",
			Note:    "It stays stopped until you resume it under Settings, Admin, Spend.",
		}); err != nil {
			return err
		}
		return database.Notify(ctx, tx, ChannelCompute, "")
	})
	if err != nil {
		return false, fmt.Errorf("stop the fleet at its spend limit: %w", err)
	}
	return tripped, nil
}
