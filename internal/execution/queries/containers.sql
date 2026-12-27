-- name: LockContainer :one
select c.id, c.release_id, c.image_build_id, c.state, c.host_id, c.volume_wait_at, c.volume_ready_at, c.ready_at, c.changes_sha256,
       coalesce((select w.kind from workloads w where w.id = c.workload_id), '')::text as workload_kind
from containers c where c.id = @id
for update of c;

-- name: StopContainer :exec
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

-- name: LockGivenUpReleases :many
select r.id from releases r
where r.id = any(@ids::uuid[]) and gave_up(r, @start_failure_limit)
order by r.id
for update;

-- name: GivenUpReleases :many
select r.id, r.start_failures, r.load_error, last_stop.stopped_at, coalesce(last_stop.reason, '')::text as reason
from releases r
left join lateral (
    select lc.stopped_at, coalesce(nullif(lc.exit_message, ''), lc.stop_reason)::text as reason
    from containers lc
    where lc.release_id = r.id and lc.purpose = 'serve'
    order by lc.id desc limit 1
) last_stop on true
where r.id = any(@ids::uuid[]) and gave_up(r, @start_failure_limit);

-- name: RetryReleaseStarts :exec
update releases set start_failures = @start_failures, load_error = null where id = any(@ids::uuid[]);

-- name: ContainerDatabase :one
select database_root(c.workload_id)::uuid as database_id
from containers c
where c.id = @id and database_root(c.workload_id) is not null;

-- name: ChangesSuperseded :one
-- Whether the preview runs other changes than the ones given. The share lock
-- keeps them until the failure of a container that ran those is recorded.
select (p.changes_sha256 is distinct from sqlc.narg('changes')::bytea)::bool
from previews p where p.release_id = @release_id
for share;

-- name: RecordContainerChanges :one
-- Records the changes a preview's container holds and whether its preview
-- runs others. The share lock orders this with a change of the preview: one
-- of the two sees the other and wakes the container's host.
with preview as (
    select p.changes_sha256 from previews p where p.release_id = @release_id for share
)
update containers c set changes_sha256 = sqlc.narg('changes')::bytea
from preview p where c.id = @id
returning (p.changes_sha256 is distinct from c.changes_sha256)::bool as due;

-- name: HostsOfRelease :many
select distinct host_id::uuid as host_id from containers
where release_id = @release_id::uuid and state <> 'stopped' and host_id is not null;
