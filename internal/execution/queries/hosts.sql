-- name: DrainContainersOnHost :many
update containers
set state = 'draining', drain_started_at = now(), exit_message = 'its host stopped serving'
where host_id = @host_id and state in ('starting', 'ready')
  and (sqlc.narg(workspace_ids)::uuid[] is null or workspace_id = any(sqlc.narg(workspace_ids)::uuid[]))
returning id, release_id, image_build_id;

-- name: MovableReleasesOnHosts :many
select distinct r.id
from containers c
join releases r on r.id = c.release_id
where c.host_id = any(@host_ids::uuid[]) and c.state <> 'stopped' and c.purpose = 'serve' and release_moves(r.spec);

-- name: StoppedContainersAmong :many
select id from containers where id = any(@ids::uuid[]) and state = 'stopped';

-- name: QueuedReleasesPinnedToHost :many
-- The releases with queued tasks that name the machine host, in the given
-- workspaces or else in those the host serves.
select distinct on (t.release_id) t.release_id, t.workspace_id, r.version, r.spec
from hosts h
join tasks t on t.status = 'queued' and t.workspace_id = any(coalesce(
    sqlc.narg(workspace_ids)::uuid[], array(select hw.workspace_id from host_workspaces hw where hw.host_id = h.id)))
join releases r on r.id = t.release_id
where h.id = @host_id and h.kind = 'machine'
  and r.spec -> 'placement' ->> 'machine' = h.name
order by t.release_id;
