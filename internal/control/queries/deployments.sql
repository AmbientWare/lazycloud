-- name: ListWorkloads :many
-- Deployed live workloads of live apps by app, name and kind after the
-- cursor. state <> 'stopped' lets the running count read the live-container
-- index.
select w.id, a.name as app_name, w.name, w.kind, w.desired_state, a.state as app_state,
       r.version, r.id as release_id, w.created_at, r.created_at as deployed_at,
       (select count(*) from releases wr
        join containers c on c.release_id = wr.id
        where wr.workload_id = w.id and c.state <> 'stopped' and c.state in ('ready', 'draining'))::int as running_containers
from apps a
join workloads w on w.app_id = a.id
join releases r on r.id = w.active_release_id
where a.workspace_id = @workspace_id
  and a.state <> 'deleted'
  and not a.system
  and w.desired_state <> 'deleted'
  and (sqlc.narg(app)::text is null or a.name = sqlc.narg(app)::text)
  and (sqlc.narg(kind)::text is null or w.kind = sqlc.narg(kind)::text)
  and (sqlc.narg(name)::text is null or w.name = sqlc.narg(name)::text)
  and (sqlc.narg(id)::uuid is null or w.id = sqlc.narg(id)::uuid)
  and (not @limited::bool or a.name = any(@reach::text[]))
  and (sqlc.narg(search)::text is null
       or strpos(a.name, sqlc.narg(search)::text) > 0 or strpos(lower(w.name), sqlc.narg(search)::text) > 0)
  and (a.name, w.name, w.kind) > (@after_app::text, @after_name::text, @after_kind::text)
order by a.name, w.name, w.kind
limit sqlc.arg(max_rows)::bigint;

-- name: FindWorkload :one
-- The deployed live workload an app, kind and name address; a workload only
-- working-tree calls created has no active release and is not addressable.
select w.id, a.system
from workloads w
join apps a on a.id = w.app_id
where a.workspace_id = @workspace_id and a.name = @app_name and a.state <> 'deleted'
  and w.kind = @kind and w.name = @name and w.desired_state <> 'deleted'
  and w.active_release_id is not null;

-- name: WorkloadView :one
select w.id, a.name as app_name, w.name, w.kind, w.desired_state, a.state as app_state,
       r.version, r.id as release_id, w.created_at, r.created_at as deployed_at,
       (select count(*) from releases wr
        join containers c on c.release_id = wr.id
        where wr.workload_id = w.id and c.state <> 'stopped' and c.state in ('ready', 'draining'))::int as running_containers
from workloads w
join apps a on a.id = w.app_id
left join releases r on r.id = w.active_release_id
where a.workspace_id = @workspace_id and w.id = @id;

-- name: WorkloadRelease :one
select r.id, w.name, r.version, r.created_at, r.spec
from workloads w
join apps a on a.id = w.app_id
join releases r on r.id = coalesce(
    (select v.id from releases v where v.workload_id = w.id and v.version = sqlc.narg(version)::int),
    case when sqlc.narg(version)::int is null then w.active_release_id end)
where a.workspace_id = @workspace_id and w.id = @id;

-- name: LockWorkload :one
select w.id, w.desired_state, w.active_release_id, a.state as app_state, a.name as app_name, a.system
from workloads w
join apps a on a.id = w.app_id
where a.workspace_id = @workspace_id and w.id = @id
for update of w;

-- name: SetWorkloadState :exec
update workloads
set desired_state = @desired_state,
    deleted_at = case when @desired_state = 'deleted' then now() else deleted_at end
where id = @id;

-- name: ReleaseByVersion :one
select id from releases where workload_id = @workload_id and version = @version;

-- name: ReleaseImage :one
select (spec -> 'image')::jsonb as image from releases where id = @id;

-- name: HoldWorkspaceImage :one
select w.image_digest from workspace_images w
join images i on i.digest = w.image_digest
where w.workspace_id = @workspace_id and i.id = @image_id
for share of w;

-- name: SetActiveRelease :exec
update workloads set active_release_id = @release_id::uuid where id = @id;

-- name: ListVersions :many
select r.id, r.version::int as version, r.created_at, (r.id = w.active_release_id)::bool as active
from releases r
join workloads w on w.id = r.workload_id
where r.workload_id = @workload_id and r.version is not null and r.version < @before
order by r.version desc
limit sqlc.arg(max_rows)::bigint;

-- name: PlanWorkloads :many
select w.kind, w.name,
       (select count(*) from releases r where r.workload_id = w.id and r.version is not null)::int as versions
from workloads w
where w.app_id = @app_id and w.desired_state <> 'deleted' and w.active_release_id is not null
order by w.kind, w.name;
