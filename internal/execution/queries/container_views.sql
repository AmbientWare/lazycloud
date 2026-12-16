-- name: ContainerViews :many
select c.id, a.name as app_name, w.name as function_name, r.id as release_id, r.version, c.state,
       c.stop_reason, c.exit_message, c.slots, c.cpu_millis, c.memory_bytes,
       c.created_at, c.ready_at, c.stopped_at,
       (select count(*) from attempts at where at.container_id = c.id and at.state = 'running')::int as running,
       w.kind, c.purpose, c.exit_code, c.gpu_count, h.name as host_name,
       c.keep_warm_seconds, c.active_until, scale_holds(c) as held,
       coalesce(r.spec #>> '{image,reference}', '')::text as image
from containers c
join releases r on r.id = c.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
left join hosts h on h.id = c.host_id
where c.id = any(@ids::uuid[]) and c.workspace_id = @workspace_id
order by c.id desc;

-- name: WorkspaceContainerIDs :many
select c.id from containers c
where c.workspace_id = @workspace_id and c.release_id is not null and c.id < @before
  and not exists (select 1 from workloads w join apps a on a.id = w.app_id
                  where w.id = c.workload_id and a.system)
order by c.id desc
limit @max_rows;

-- name: LiveWorkspaceContainerIDs :many
select c.id from containers c
where c.workspace_id = @workspace_id and c.state <> 'stopped' and c.release_id is not null and c.id < @before
  and not exists (select 1 from workloads w join apps a on a.id = w.app_id
                  where w.id = c.workload_id and a.system)
order by c.id desc
limit @max_rows;

-- name: WorkloadContainerIDs :many
select k.id
from workloads w
join apps a on a.id = w.app_id
cross join lateral (
    select c.id from containers c
    where c.workload_id = w.id and c.id < @before
    order by c.id desc
    limit @max_rows
) k
where a.workspace_id = @workspace_id
  and not a.system
  and (sqlc.narg(app)::text is null or a.name = sqlc.narg(app)::text)
  and (sqlc.narg(workload_id)::uuid is null or w.id = sqlc.narg(workload_id)::uuid)
order by k.id desc
limit @max_rows;

-- name: LiveWorkloadContainerIDs :many
select k.id
from workloads w
join apps a on a.id = w.app_id
cross join lateral (
    select c.id from containers c
    where c.workload_id = w.id and c.state <> 'stopped' and c.id < @before
    order by c.id desc
    limit @max_rows
) k
where a.workspace_id = @workspace_id
  and not a.system
  and (sqlc.narg(app)::text is null or a.name = sqlc.narg(app)::text)
  and (sqlc.narg(workload_id)::uuid is null or w.id = sqlc.narg(workload_id)::uuid)
order by k.id desc
limit @max_rows;

-- name: LockContainerInWorkspace :one
select state, host_id, release_id from containers
where id = @id and workspace_id = @workspace_id and release_id is not null
for update;

-- name: DrainContainer :exec
update containers set state = 'draining', drain_started_at = now(), exit_message = @exit_message
where id = @id and state in ('starting', 'ready');

-- name: LiveFunctionContainers :many
select id from containers
where workspace_id = @workspace_id and state <> 'stopped' and state in ('pending', 'starting', 'ready')
  and release_id is not null
order by id
limit @row_limit;

-- name: FleetWorkToStop :many
select c.id
from containers c
join workspaces ws on ws.id = c.workspace_id
left join releases r on r.id = c.release_id
left join image_builds b on b.id = c.image_build_id
where (c.state in ('pending', 'starting', 'ready')
       or c.state = 'draining' and exists (select 1 from attempts a where a.container_id = c.id and a.state = 'running'))
  and (ws.connection_id is null or b.mirror is true)
  and coalesce(r.spec -> 'placement' ->> 'machine', '') = ''
  and database_of(c.workload_id) is null
  and c.id > @after_id
order by c.id
limit @row_limit;

-- name: HoldFleetStopped :one
-- A resume waits for the container being stopped, and none stops after it.
select stopped_at from fleet_guard where stopped_at is not null for share;
