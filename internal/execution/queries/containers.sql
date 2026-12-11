-- name: LockContainer :one
select id, release_id, image_build_id, state, host_id, volume_wait_at, volume_ready_at, ready_at from containers where id = @id for update;

-- name: StopContainer :exec
-- A drain records why the platform stops the container, and the host's
-- report of that stop keeps it.
update containers
set state = 'stopped', stop_reason = @stop_reason,
    exit_message = case when @stop_reason::text = 'stopped' then coalesce(exit_message, @exit_message) else @exit_message end,
    exit_code = sqlc.narg('exit_code'), stopped_at = now()
where id = @id;

-- name: RunningAttemptsOnContainer :many
select id from attempts where container_id = @container_id and state = 'running' order by id;

-- name: RecordLoadError :one
-- Records the release's load error and whether it had none, which is when
-- it stops starting; a concurrent first record waits on the row and then
-- finds one.
update releases set load_error = @load_error where id = @id returning (old.load_error is null)::bool as first;

-- name: ReleaseHasPlacedContainer :one
select exists (
    select 1 from containers where release_id = @release_id::uuid and id <> @id and state not in ('pending', 'stopped')
)::bool;

-- name: CountStartFailure :one
update releases
set start_failures = case when @final::bool then greatest(start_failures + 1, @start_failure_limit::int) else start_failures + 1 end
where id = @id
returning start_failures;

-- name: ClearServedDatabaseStartFailures :exec
update releases r
set start_failures = 0
from containers c
where c.id = @container_id and r.id = c.release_id and r.start_failures <> 0
  and database_of(r.workload_id) is not null
  and c.ready_at <= now() - make_interval(secs => @steady_seconds::float8);

-- name: LockStoppedReleases :many
select r.id, r.start_failures, r.load_error, last_stop.stopped_at, coalesce(last_stop.reason, '')::text as reason
from releases r
left join lateral (
    select lc.stopped_at, coalesce(nullif(lc.exit_message, ''), lc.stop_reason)::text as reason
    from containers lc
    where lc.release_id = r.id and lc.purpose = 'serve'
    order by lc.id desc limit 1
) last_stop on true
where r.id = any(@ids::uuid[]) and (r.load_error is not null or r.start_failures >= @start_failure_limit::int)
order by r.id
for update of r;

-- name: RetryReleaseStarts :exec
update releases set start_failures = @start_failures, load_error = null where id = any(@ids::uuid[]);

-- name: ContainerDatabase :one
select database_root(c.workload_id)::uuid as database_id
from containers c
where c.id = @id and database_root(c.workload_id) is not null;
