-- name: FleetGuard :one
select enabled, limit_micros, start_minute_utc, end_minute_utc, counted_from, stopped_at, stopped_micros, now()::timestamptz as now
from fleet_guard;

-- name: SetFleetGuard :exec
update fleet_guard
set counted_from = case when enabled then counted_from else now() end,
    enabled = @enabled, limit_micros = sqlc.narg(limit_micros), start_minute_utc = @start_minute_utc, end_minute_utc = @end_minute_utc;

-- name: TripFleetGuardIfUnchanged :execrows
update fleet_guard
set stopped_at = now(), stopped_micros = @spent_micros::bigint
where stopped_at is null and enabled and limit_micros = @limit_micros::bigint and counted_from = @counted_from
  and start_minute_utc = @start_minute_utc and end_minute_utc = @end_minute_utc;

-- name: StopFleet :exec
update fleet_guard set stopped_at = now(), stopped_micros = null where stopped_at is null;

-- name: ResumeFleet :execrows
update fleet_guard set stopped_at = null, stopped_micros = null, counted_from = now() where stopped_at is not null;
