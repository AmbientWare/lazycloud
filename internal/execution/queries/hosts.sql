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

-- name: QueuedRunsPinnedToHost :many
-- The run releases, working tree and preview, with queued tasks that only
-- the machine host may take.
select distinct t.release_id, h.name
from hosts h
join host_workspaces hw on hw.host_id = h.id
join tasks t on t.workspace_id = hw.workspace_id and t.status = 'queued'
join releases r on r.id = t.release_id
where h.id = @host_id and h.kind = 'machine'
  and coalesce(r.version, 0) <= 0
  and r.spec -> 'placement' ->> 'machine' = h.name
order by t.release_id;
