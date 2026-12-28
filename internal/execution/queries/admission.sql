-- name: MissingWorkspaceImage :one
with requested as (
    select unnest(@image_ids::text[]) as id, unnest(@refs::text[]) as ref
), ordered as (
    select distinct id, ref from requested order by id, ref
)
select id::text from ordered
where not hold_workspace_image(@workspace_id::uuid, id, nullif(ref, ''))
limit 1;

-- name: LockFunction :exec
select 1 from workloads w
join apps a on a.id = w.app_id
where a.workspace_id = @workspace_id and a.name = @app_name
  and w.kind = 'function' and w.name = @name and w.desired_state <> 'deleted'
for update of w;

-- name: FunctionForSubmit :one
select w.id, w.name, w.desired_state, a.name as app_name, a.state as app_state,
       r.id as release_id, r.version, r.spec,
       (p.release_id is not null)::bool as preview, coalesce(preview_live(p), false)::bool as preview_live
from workloads w
join apps a on a.id = w.app_id
join releases r on r.id = coalesce(sqlc.narg(release_id)::uuid, w.active_release_id) and r.workload_id = w.id
left join previews p on p.release_id = r.id
where a.workspace_id = @workspace_id and a.name = @app_name and a.state <> 'deleted'
  and w.kind = 'function' and w.name = @name and w.desired_state <> 'deleted';

-- name: CountQueuedTasks :one
select count(*) from tasks where workload_id = @workload_id and status = 'queued';

-- name: CountLiveReleaseContainers :one
select count(*)::int from containers where release_id = @release_id::uuid and state <> 'stopped';

-- name: LockUpstreamTasks :many
-- FOR SHARE holds each upstream's status until the submit commits, so an
-- upstream either finished before and is read here, or finishes after and
-- sees the new dependency rows.
select id, status from tasks
where id = any(@ids::uuid[]) and workspace_id = @workspace_id
order by id
for share;

-- name: ResultSizes :many
select task_id, octet_length(data)::bigint as bytes from task_results where task_id = any(@task_ids::uuid[]);

-- name: ParentTask :one
select t.id, t.root_task_id, r.submitted_by
from tasks t
join tasks r on r.id = coalesce(t.root_task_id, t.id)
where t.id = @id and t.workspace_id = @workspace_id;

-- name: InsertTasks :many
with input as materialized (
    select uuidv7() as id, i as ord, (@data::bytea[])[i] as data,
           (@unmet::int[])[i] as unmet
    from generate_subscripts(@data::bytea[], 1) as i
), task as (
    insert into tasks (id, workspace_id, workload_id, release_id, status, max_attempts,
                       parent_task_id, root_task_id, unmet_dependencies, scheduled_for, traceparent, submitted_by)
    select input.id, @workspace_id, @workload_id, @release_id, 'queued', @max_attempts,
           sqlc.narg(parent_task_id)::uuid, sqlc.narg(root_task_id)::uuid, input.unmet,
           sqlc.narg(scheduled_for)::timestamptz, sqlc.narg(traceparent)::text, sqlc.narg(submitted_by)::uuid
    from input
    order by input.ord
    returning tasks.id, tasks.created_at
), task_input as (
    insert into task_inputs (task_id, data)
    select input.id, input.data from input
)
select task.id, task.created_at
from input
join task on task.id = input.id
order by input.ord;

-- name: InsertDependencies :exec
insert into task_dependencies (task_id, depends_on)
select unnest(@task_ids::uuid[]), unnest(@depends_on::uuid[]);
