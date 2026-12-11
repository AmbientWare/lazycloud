-- name: TaskStatus :one
select status from tasks where id = @id and workspace_id = @workspace_id;

-- name: WorkloadInWorkspace :one
select w.id from workloads w join apps a on a.id = w.app_id
where w.id = @id and a.workspace_id = @workspace_id;

-- name: ContainerStateInWorkspace :one
select state from containers where id = @id and workspace_id = @workspace_id;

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
    insert into task_logs (task_id, attempt, stream, data, logged_at, workload_id, container_id)
    select a.task_id, a.number, line.stream, line.data, line.logged_at, r.workload_id, c.id
    from line
    join attempts a on a.id = line.attempt_id
    join containers c on c.id = a.container_id
    join releases r on r.id = c.release_id
    where c.id = @container_id and c.host_id = @host_id
    order by line.ord
    returning task_id, workload_id
)
select distinct task_id, workload_id from inserted;

-- name: PruneTaskLogs :execrows
-- Deletes the lines of up to max_tasks tasks of the workspaces that ended
-- longer ago than the retention, and marks the tasks so they are not
-- visited again.
with due as (
    select t.id from tasks t
    where t.workspace_id = any(@workspace_ids::uuid[]) and not t.logs_pruned
      and t.finished_at < now() - make_interval(secs => @retention_seconds::float8)
    limit @max_tasks
    for update skip locked
), gone as (
    delete from task_logs l using due where l.task_id = due.id
)
update tasks t set logs_pruned = true from due where t.id = due.id;
