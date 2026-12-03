-- name: OverdueAttempts :many
select a.id, a.deadline_at, c.host_id
from attempts a
join containers c on c.id = a.container_id
where a.state = 'running'
  and a.deadline_at < now()
  and (a.deadline_at, a.id) > (@after_deadline_at::timestamptz, @after_id::uuid)
order by a.deadline_at, a.id
limit @batch_size;

-- name: StuckStartingContainers :many
select c.id, c.assigned_at::timestamptz as assigned_at
from containers c
where c.state = 'starting'
  and c.assigned_at < now() - make_interval(secs => @timeout_seconds::float8)
  and (c.assigned_at, c.id) > (@after_assigned_at::timestamptz, @after_id::uuid)
order by c.assigned_at, c.id
limit @batch_size;

-- name: LockStuckStartingContainer :execrows
select id from containers
where id = @id
  and state = 'starting'
  and assigned_at < now() - make_interval(secs => @timeout_seconds::float8)
for update;

-- name: LockLiveContainersOnHost :many
select id from containers
where host_id = @host_id and state <> 'stopped'
order by id
for update;

-- name: StalePendingContainers :many
select c.id, c.created_at, coalesce(c.capacity_wait, '')::text as wait,
       (w.connection_id is not null)::bool as connected
from containers c
join workspaces w on w.id = c.workspace_id
left join releases r on r.id = c.release_id
left join hosts h on h.id = c.capacity_host_id
where c.state = 'pending'
  and c.created_at < now() - make_interval(secs => @timeout_seconds::float8)
  and coalesce(r.spec -> 'placement' ->> 'machine', '') = ''
  and (c.capacity_wait in ('cooldown', 'quota', 'margin', 'no_offer') or c.capacity_wait = 'provisioning' and h.phase = 'requested')
  and (c.created_at, c.id) > (@after_created_at::timestamptz, @after_id::uuid)
order by c.created_at, c.id
limit @batch_size;

-- name: LockStalePendingContainer :execrows
select c.id from containers c
left join hosts h on h.id = c.capacity_host_id
where c.id = @id and c.state = 'pending'
  and c.created_at < now() - make_interval(secs => @timeout_seconds::float8)
  and (c.capacity_wait in ('cooldown', 'quota', 'margin', 'no_offer') or c.capacity_wait = 'provisioning' and h.phase = 'requested')
for update of c;
