-- name: TaskStatus :one
select status from tasks where id = @id and workspace_id = @workspace_id;

-- A function's lines are its tasks'. Every other workload runs no task, so
-- its lines are its containers' output.

-- name: WorkloadInWorkspace :one
select (w.kind <> 'function')::bool as output from workloads w join apps a on a.id = w.app_id
where w.id = @id and a.workspace_id = @workspace_id;

-- name: ContainerStateInWorkspace :one
select c.state, (w.kind is distinct from 'function')::bool as output
from containers c
left join workloads w on w.id = c.workload_id
where c.id = @id and c.workspace_id = @workspace_id;

-- Readers page by (writer, id) and stop at the first unsettled line: one
-- whose writer is not below the oldest running transaction, so an earlier
-- line may still commit.

-- name: LogCursor :one
select writer::text::bigint as writer from task_logs where id = @id;

-- name: TaskLogsAfter :many
select id, task_id, attempt, stream, data, logged_at, writer::text::bigint as writer,
       (writer < pg_snapshot_xmin(pg_current_snapshot()))::bool as settled
from task_logs
where task_id = @key and (writer, id) > ((@after_writer::bigint)::text::xid8, @after_id::bigint)
order by writer, id
limit @max_entries;

-- name: WorkloadLogsAfter :many
select id, task_id, attempt, stream, data, logged_at, writer::text::bigint as writer,
       (writer < pg_snapshot_xmin(pg_current_snapshot()))::bool as settled
from task_logs
where workload_id = @key and (writer, id) > ((@after_writer::bigint)::text::xid8, @after_id::bigint)
order by writer, id
limit @max_entries;

-- name: ContainerLogsAfter :many
select id, task_id, attempt, stream, data, logged_at, writer::text::bigint as writer,
       (writer < pg_snapshot_xmin(pg_current_snapshot()))::bool as settled
from task_logs
where container_id = @key and (writer, id) > ((@after_writer::bigint)::text::xid8, @after_id::bigint)
order by writer, id
limit @max_entries;

-- name: TaskLogTail :one
select writer::text::bigint as writer, id from task_logs
where task_id = @key
order by writer desc, id desc
offset @tail - 1
limit 1;

-- name: WorkloadLogTail :one
select writer::text::bigint as writer, id from task_logs
where workload_id = @key
order by writer desc, id desc
offset @tail - 1
limit 1;

-- name: ContainerLogTail :one
select writer::text::bigint as writer, id from task_logs
where container_id = @key
order by writer desc, id desc
offset @tail - 1
limit 1;

-- name: InsertLogs :many
with line as (
    select i as ord, (@attempt_ids::uuid[])[i] as attempt_id, (@streams::text[])[i] as stream,
           (@data::text[])[i] as data, (@logged_at::timestamptz[])[i] as logged_at
    from generate_subscripts(@attempt_ids::uuid[], 1) as i
), inserted as (
    insert into task_logs (task_id, attempt, stream, data, logged_at, workload_id, container_id, expires_at)
    select a.task_id, a.number, line.stream, line.data, line.logged_at, r.workload_id, c.id,
           line.logged_at + make_interval(secs => @retention_seconds::float8)
    from line
    join attempts a on a.id = line.attempt_id
    join containers c on c.id = a.container_id
    join releases r on r.id = c.release_id
    where c.id = @container_id and c.host_id = @host_id
    order by line.ord
    returning task_id, workload_id
)
select distinct task_id, workload_id from inserted;

-- name: ContainerWorkspace :one
select workspace_id from containers where id = @id;

-- name: PruneTaskLogs :execrows
delete from task_logs where id in (
    select old.id from task_logs old where old.expires_at <= now()
    order by old.expires_at
    limit @max_rows
    for update skip locked
);
