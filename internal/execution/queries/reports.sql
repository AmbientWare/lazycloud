-- name: MarkContainerReady :exec
update containers
set state = 'ready', ready_at = now(),
    active_until = case when keep_warm_seconds is null then active_until
                        else greatest(active_until, now() + make_interval(secs => keep_warm_seconds)) end
where id = @id and state = 'starting';

-- name: RecordVolumeWait :exec
update containers set volume_wait_at = now(), volume_ready_at = null where id = @id and state = 'starting';

-- name: RecordVolumeReady :exec
update containers set volume_ready_at = now() where id = @id and volume_wait_at is not null and volume_ready_at is null;

-- name: RecordDiskWait :one
update containers set disk_wait_at = now()
where id = @id and host_id = @host_id and state = 'starting' and disk_wait_at is null
returning release_id;

-- name: DrainUnhealthyDatabaseContainer :one
update containers
set state = 'draining', drain_started_at = now(), exit_message = 'the database failed its health check'
where id = @id and state in ('starting', 'ready') and database_of(workload_id) is not null
returning host_id;

-- name: ResetStartFailures :exec
update releases set start_failures = 0, load_error = null
where id = @id and (start_failures <> 0 or load_error is not null) and database_of(workload_id) is null;

-- name: LiveContainersOnHost :many
select id, state from containers where host_id = @host_id and state <> 'stopped' order by id;

-- name: AttemptStates :many
select id, container_id, state from attempts where id = any(@ids::uuid[]);

-- name: OmittedRunningAttempts :many
select id from attempts
where container_id = @container_id
  and state = 'running'
  and started_at < sqlc.arg(observed_at)::timestamptz - make_interval(secs => @grace_seconds::float8)
  and not (id = any(@reported::uuid[]))
order by id;
