-- name: LockLiveContainersOfReleases :many
select id from containers
where release_id = any(@release_ids::uuid[]) and purpose = 'serve' and state in ('starting', 'ready')
  and (sqlc.narg(created_before)::timestamptz is null or created_at < sqlc.narg(created_before))
order by id
for update;

-- name: DrainLockedContainers :many
update containers
set state = 'draining', drain_started_at = now(), exit_message = 'replaced by a new container'
where id = any(@ids::uuid[]) and state in ('starting', 'ready')
returning id, host_id, release_id;
