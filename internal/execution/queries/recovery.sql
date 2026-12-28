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

-- name: LockStuckStartingContainer :one
select (c.volume_wait_at is not null and c.volume_ready_at is null)::bool as waiting_for_volume
from containers c
where c.id = @id
  and c.state = 'starting'
  and coalesce(c.volume_ready_at, c.assigned_at) < now() - make_interval(secs => @timeout_seconds::float8)
for update;

-- name: StartingBlockVolumes :many
select c.id as container_id,
       (v.blocked_at is not null)::bool as blocked,
       coalesce(v.holder_container_id = c.id and v.released_at is null and v.mounted_at is not null, false)::bool as mounted,
       (case when v.state = 'lost' then 'lost'
             when v.state = 'deleting' or v.delete_requested_at is not null then 'deleting'
             else coalesce(v.failure_code, '') end)::text as unavailable,
       coalesce(v.failure_message, '')::text as message
from containers c
join databases d on d.id = database_of(c.workload_id)
join block_volumes v on v.id = d.block_volume_id
where c.id = any(@container_ids::uuid[]);

-- name: ContainersWaitingForVolume :many
select distinct on (c.workload_id) c.workload_id::uuid as workload_id, c.id, c.volume_wait_at::timestamptz as volume_wait_at
from containers c
where c.workload_id = any(@workload_ids::uuid[]) and c.state = 'starting' and c.volume_wait_at is not null and c.volume_ready_at is null
order by c.workload_id, c.id desc;

-- name: DatabaseContainersWaitingForHost :many
select distinct on (c.workload_id) c.workload_id::uuid as workload_id, c.created_at, coalesce(c.capacity_wait, '')::text as wait
from containers c
where c.workload_id = any(@workload_ids::uuid[]) and c.state = 'pending' and c.purpose = 'serve'
  and database_of(c.workload_id) is not null
order by c.workload_id, c.id desc;

-- name: DatabaseWorkloadsWithNoContainer :many
select w.id as workload_id, a.workspace_id
from workloads w
join apps a on a.id = w.app_id
where w.id = any(@workload_ids::uuid[]) and w.desired_state = 'active' and database_of(w.id) is not null
  and not exists (select 1 from containers c where c.workload_id = w.id and c.state <> 'stopped' and c.purpose = 'serve')
order by w.id;

-- name: OverdueDatabaseDrains :many
select distinct on (c.workload_id) c.workload_id::uuid as workload_id, c.drain_started_at::timestamptz as drain_started_at
from containers c
where c.workload_id = any(@workload_ids::uuid[]) and c.state = 'draining' and c.purpose = 'serve'
  and database_of(c.workload_id) is not null
  and c.drain_started_at < now() - make_interval(secs => @drain_seconds::float8)
order by c.workload_id, c.drain_started_at;

-- name: LockLiveContainersOnHostInIDOrder :many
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
  and database_of(c.workload_id) is null
  and (c.capacity_wait in ('cooldown', 'quota', 'margin', 'no_offer', 'processor') or c.capacity_wait = 'provisioning' and h.phase = 'requested')
  and (c.created_at, c.id) > (@after_created_at::timestamptz, @after_id::uuid)
order by c.created_at, c.id
limit @batch_size;

-- name: LockStalePendingContainer :execrows
select c.id from containers c
left join hosts h on h.id = c.capacity_host_id
where c.id = @id and c.state = 'pending'
  and c.created_at < now() - make_interval(secs => @timeout_seconds::float8)
  and database_of(c.workload_id) is null
  and (c.capacity_wait in ('cooldown', 'quota', 'margin', 'no_offer', 'processor') or c.capacity_wait = 'provisioning' and h.phase = 'requested')
for update of c;
