-- name: InsertContainerLogs :many
with line as (
    select i as ord, (@streams::text[])[i] as stream, (@data::text[])[i] as data,
           (@logged_at::timestamptz[])[i] as logged_at,
           nullif((@requests::uuid[])[i], '00000000-0000-0000-0000-000000000000'::uuid) as request_id
    from generate_subscripts(@streams::text[], 1) as i
), inserted as (
    insert into container_logs (container_id, workload_id, stream, data, logged_at, request_id, expires_at)
    select c.id, c.workload_id, line.stream, line.data, line.logged_at, line.request_id,
           line.logged_at + make_interval(secs => @retention_seconds::float8)
    from line
    join containers c on c.id = @container_id and c.host_id = @host_id
    order by line.ord
    returning container_id
)
select distinct c.release_id::uuid as release_id, c.workload_id::uuid as workload_id
from inserted join containers c on c.id = inserted.container_id where c.release_id is not null;

-- name: ReleaseLogsAfter :many
select l.*
from containers c
join container_logs l on l.container_id = c.id
where c.release_id = @release_id::uuid and l.id > @after
order by l.id
limit @max_entries;

-- name: ReleaseContainer :one
select id, state, host_id from containers
where release_id = @release_id::uuid and state <> 'stopped'
order by created_at desc, id desc
limit 1;

-- name: RequestLogsAfter :many
select l.*
from container_logs l
join containers c on c.id = l.container_id
where l.request_id = @request_id and c.workspace_id = @workspace_id and l.id > @after
order by l.id
limit @max_entries;

-- name: PruneContainerLogs :execrows
delete from container_logs where id in (
    select old.id from container_logs old where old.expires_at <= now()
    order by old.expires_at
    limit @max_rows
    for update skip locked
);

-- name: WorkloadOutputAfter :many
select l.*
from container_logs l
where l.workload_id = @workload_id and l.id > @after
order by l.id
limit @max_entries;

-- name: WorkloadOutputTail :one
select id from container_logs
where workload_id = @workload_id
order by id desc
offset @tail - 1
limit 1;

-- name: ContainerOutputTail :one
select id from container_logs
where container_id = @container_id
order by id desc
offset @tail - 1
limit 1;

-- name: ContainerOutputAfter :many
select l.*
from container_logs l
where l.container_id = @container_id and l.id > @after
order by l.id
limit @max_entries;

-- name: ReleaseLogTail :one
select coalesce(min(t.id), 0)::bigint as first
from (
    select l.id from containers c
    join container_logs l on l.container_id = c.id
    where c.release_id = @release_id::uuid
    order by l.id desc
    limit @tail
) t;
