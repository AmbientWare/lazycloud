-- name: WorkloadsReceiving :many
select a.name as app, w.kind, w.name, w.active_release_id::uuid as release_id
from apps a
join workloads w on w.app_id = a.id
join releases r on r.id = w.active_release_id
where a.workspace_id = @workspace_id and a.state <> 'deleted' and not a.system and w.desired_state = 'active'
  and exists (select 1 from jsonb_array_elements_text(coalesce(r.spec -> 'secrets', '[]'::jsonb)) s(name)
              where s.name = any(@names::text[]))
order by a.name, w.kind, w.name;

-- name: LockLiveContainersOfReleases :many
select id from containers
where release_id = any(@release_ids::uuid[]) and state in ('starting', 'ready')
order by id
for update;

-- name: DrainLockedContainers :many
update containers
set state = 'draining', drain_started_at = now()
where id = any(@ids::uuid[]) and state in ('starting', 'ready')
returning id, host_id, release_id;
