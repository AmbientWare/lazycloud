-- name: InsertContainerLogs :many
with line as (
    select i as ord, (@streams::text[])[i] as stream, (@data::text[])[i] as data,
           (@logged_at::timestamptz[])[i] as logged_at,
           nullif((@requests::uuid[])[i], '00000000-0000-0000-0000-000000000000'::uuid) as request_id
    from generate_subscripts(@streams::text[], 1) as i
), inserted as (
    insert into container_logs (container_id, workspace_id, workload_id, stream, data, logged_at, request_id)
    select c.id, c.workspace_id, c.workload_id, line.stream, line.data, line.logged_at, line.request_id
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

-- name: PreviewOutputCursor :one
select l.writer::text::bigint as writer from container_logs l
join containers c on c.id = l.container_id
where l.id = @id and c.release_id = @release_id::uuid
union all
select l.writer::text::bigint from task_logs l
join containers c on c.id = l.container_id
where l.id = @id and c.release_id = @release_id::uuid;

-- name: PreviewOutputAfter :many
select l.id, c.id as container_id, l.stream, l.data, l.logged_at, l.writer::text::bigint as writer,
       (l.writer < pg_snapshot_xmin(pg_current_snapshot()))::bool as settled
from containers c
cross join lateral (
    select o.id, o.stream, o.data, o.logged_at, o.writer from container_logs o
    where o.container_id = c.id and (o.writer, o.id) > ((@after_writer::bigint)::text::xid8, @after_id::bigint)
    union all
    select t.id, t.stream, t.data, t.logged_at, t.writer from task_logs t
    where t.container_id = c.id and (t.writer, t.id) > ((@after_writer::bigint)::text::xid8, @after_id::bigint)
) l
where c.release_id = @release_id::uuid
order by l.writer, l.id
limit @max_entries;

-- name: ReleaseContainer :one
select c.id, c.state,
       exists (select 1 from previews p where p.release_id = c.release_id and p.changes_sha256 is distinct from c.changes_sha256)::bool as changes_due
from containers c
where c.release_id = @release_id::uuid and c.state <> 'stopped' and c.purpose = 'serve'
order by c.created_at desc, c.id desc
limit 1;

-- name: RequestLogsAfter :many
select l.*
from container_logs l
join containers c on c.id = l.container_id
where l.request_id = @request_id and c.workspace_id = @workspace_id and l.id > @after
order by l.id
limit @max_entries;

-- name: RequestExists :one
select exists (
    select 1 from http_requests h where h.id = @request_id and h.workspace_id = @workspace_id
    union all
    select 1 from container_logs l
    join containers c on c.id = l.container_id
    where l.request_id = @request_id and c.workspace_id = @workspace_id
)::bool;

-- name: PruneContainerLogs :execrows
delete from container_logs where id in (
    select old.id from container_logs old
    where old.workspace_id = any(@workspace_ids::uuid[])
      and old.logged_at < now() - make_interval(secs => @retention_seconds::float8)
    limit @max_rows
    for update skip locked
);

-- name: PruneUnownedContainerLogs :execrows
delete from container_logs where id in (
    select old.id from container_logs old
    where old.workspace_id is null and old.logged_at < now() - interval '7 days'
    limit @max_rows
    for update skip locked
);

-- name: OutputCursor :one
select writer::text::bigint as writer from container_logs where id = @id and writer is not null;

-- name: WorkloadOutputAfter :many
select id, container_id, stream, data, logged_at, writer::text::bigint as writer,
       (writer < pg_snapshot_xmin(pg_current_snapshot()))::bool as settled
from container_logs
where workload_id = @workload_id and (writer, id) > ((@after_writer::bigint)::text::xid8, @after_id::bigint)
order by writer, id
limit @max_entries;

-- name: WorkloadOutputTail :one
select writer::text::bigint as writer, id from container_logs
where workload_id = @workload_id
order by writer desc, id desc
offset @tail - 1
limit 1;

-- name: ContainerOutputTail :one
select coalesce(min(t.id), 0)::bigint as first
from (
    select l.id from container_logs l
    where l.container_id = @container_id
    order by l.id desc
    limit @tail
) t;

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
