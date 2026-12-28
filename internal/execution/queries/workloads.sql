-- name: InstanceRelease :one
select r.id, r.workload_id, w.kind, w.name, a.name as app_name, a.workspace_id, r.version, r.spec,
       release_mounters(r.spec) as mounters,
       image_build_secrets(a.workspace_id, r.spec -> 'image' ->> 'image_id')::text[] as build_secrets,
       a.state as app_state,
       (w.desired_state <> 'deleted' and a.state = 'active' and ws.state = 'active')::bool as live
from releases r
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
join workspaces ws on ws.id = a.workspace_id
where r.id = @release_id and a.workspace_id = @workspace_id and not a.system;

-- name: InsertInstance :one
insert into containers (
    workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes, gpu_count, rate_class,
    purpose, keep_warm_seconds, command, snapshot_id, block_network, allow_list, exposed_ports, created_by_container,
    traceparent
)
select @workspace_id, r.id, r.workload_id, 'pending', 1, @cpu_millis, @memory_bytes, @gpu_count, @rate_class,
       @purpose, sqlc.narg('keep_warm_seconds'), sqlc.narg('command')::text[], sqlc.narg('snapshot_id'),
       @block_network, @allow_list::text[], @exposed_ports::int[], sqlc.narg('created_by_container'),
       sqlc.narg('traceparent')::text
from releases r where r.id = @release_id
returning id, created_at;

-- name: InstanceView :one
select c.id, c.release_id::uuid as release_id, a.name as app_name, w.name as workload_name, w.kind, c.state,
       c.purpose, c.keep_warm_seconds, c.active_until, scale_holds(c) as held, c.stop_reason, c.exit_message, c.exit_code,
       c.created_at, c.ready_at, c.host_id, c.exposed_ports, r.spec
from containers c
join releases r on r.id = c.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where c.id = @id and c.workspace_id = @workspace_id;

-- name: UpsertContainerLeases :exec
insert into container_leases (container_id, holder_id, expires_at)
select id, @holder_id, now() + make_interval(secs => @ttl_seconds::float8)
from containers where id = any(@container_ids::uuid[]) and state <> 'stopped'
order by id
on conflict (container_id, holder_id) do update set expires_at = excluded.expires_at;

-- name: LockShellContainers :exec
select id from containers
where id = any(@container_ids::uuid[]) and purpose = 'shell'
order by id
for update;

-- name: DrainClosedShells :many
update containers c
set state = 'draining', drain_started_at = now(), exit_message = 'its last shell closed'
where c.id = any(@container_ids::uuid[]) and c.purpose = 'shell' and c.state = 'ready'
  and not exists (select 1 from container_leases l where l.container_id = c.id and l.expires_at > now())
returning c.id, c.host_id;

-- name: DeleteOldContainerLeases :exec
delete from container_leases l
using containers c
where c.id = l.container_id
  and (c.state = 'stopped' or l.expires_at < now() - interval '8 days');

-- name: TouchContainer :exec
update containers
set active_until = now() + make_interval(secs => keep_warm_seconds)
where id = @id and keep_warm_seconds is not null and state <> 'stopped'
  and (active_until is null or active_until < now() + make_interval(secs => keep_warm_seconds / 2.0));

-- name: SetContainerKeepWarm :one
update containers
set keep_warm_seconds = sqlc.narg('keep_warm_seconds'),
    active_until = case when sqlc.narg('keep_warm_seconds')::int is null then null
                        else now() + make_interval(secs => sqlc.narg('keep_warm_seconds')::int) end
where id = @id and workspace_id = @workspace_id and state in ('pending', 'starting', 'ready')
returning keep_warm_seconds, active_until;

-- name: DrainIdleInstances :many
update containers c
set state = 'draining', drain_started_at = now(), exit_message = 'idle past its timeout'
where c.id in (
    select i.id from containers i
    where i.purpose <> 'serve' and i.state = 'ready'
      and i.keep_warm_seconds is not null and i.active_until < now()
      and not exists (
          select 1 from container_leases l
          where l.container_id = i.id and l.expires_at + make_interval(secs => i.keep_warm_seconds) > now()
      )
    order by i.active_until, i.id
    limit @batch_size
    for update skip locked
)
  and c.state = 'ready'
returning c.id, c.host_id;

-- name: PodReleases :many
with stalled as (
    select w.id as workload_id,
           (select c.release_id from containers c
            where c.workload_id = w.id and c.purpose = 'serve' and c.ready_at is not null
            order by c.ready_at desc limit 1) as last_ready
    from workloads w
    join apps a on a.id = w.app_id
    join releases r on r.id = w.active_release_id
    where w.kind = 'pod' and w.desired_state = 'active' and a.state = 'active'
      and gave_up(r, @start_failure_limit) and database_of(w.id) is null
),
candidates as (
    select c.release_id
    from containers c
    join releases r on r.id = c.release_id
    join workloads w on w.id = r.workload_id
    where c.state <> 'stopped' and c.purpose = 'serve' and w.kind = 'pod' and c.release_id > @after_id::uuid
    union
    select w.active_release_id
    from pod_states s
    join workloads w on w.id = s.workload_id
    where not s.parked and (s.replicas > 0 or s.woken_at > now() - make_interval(secs => @wake_seconds::float8))
      and w.active_release_id > @after_id
    union
    select last_ready from stalled where last_ready > @after_id
    union
    select w.active_release_id
    from workloads w
    join apps a on a.id = w.app_id
    join releases r on r.id = w.active_release_id
    where w.kind = 'pod' and w.desired_state = 'active' and a.state = 'active'
      and w.active_release_id > @after_id
      and coalesce((r.spec ->> 'keep_warm_seconds')::int, 0) = -1
),
batch as (
    select release_id from candidates order by release_id limit @batch_size
)
select a.workspace_id,
       w.id as workload_id,
       (w.active_release_id is not distinct from r.id and w.desired_state = 'active' and a.state = 'active'
        and ws.state = 'active')::bool as active,
       (w.desired_state <> 'active' or a.state <> 'active' or ws.state <> 'active')::bool as stopping,
       gave_up(r, @start_failure_limit)::bool as gave_up,
       s.replicas,
       coalesce(s.woken_at > now() - make_interval(secs => @wake_seconds::float8), false)::bool as woken,
       coalesce(s.parked, false)::bool as parked,
       (coalesce((r.spec ->> 'keep_warm_seconds')::int, 0) = -1)::bool as always_on,
       coalesce(nullif((r.spec ->> 'keep_warm_seconds')::int, -1), 600)::int as keep_warm_seconds,
       (jsonb_array_length(coalesce(r.spec -> 'disks', '[]'::jsonb)) > 0)::bool as has_disks,
       (database_of(w.id) is not null)::bool as database,
       (select count(*) from containers wc
        where wc.workload_id = w.id and wc.state <> 'stopped' and wc.purpose = 'serve')::int as workload_live,
       coalesce((r.spec -> 'autoscaler' ->> 'max_containers')::int, 1)::int as max_containers,
       sqlc.embed(shape),
       coalesce((r.spec -> 'pod' ->> 'block_network')::boolean, false)::bool as block_network,
       coalesce(array(select jsonb_array_elements_text(r.spec -> 'pod' -> 'allow_list')), '{}')::text[] as allow_list,
       exists (
           select 1 from containers ac
           where ac.release_id = w.active_release_id and ac.state = 'ready' and ac.purpose = 'serve'
       )::bool as active_ready,
       exists (
           select 1 from containers ac
           where ac.release_id = w.active_release_id and ac.state = 'starting' and ac.purpose = 'serve'
             and ac.disk_wait_at is not null
       )::bool as active_awaits_disk,
       coalesce(stalled.last_ready = r.id and r.id <> w.active_release_id, false)::bool as fallback,
       exists (
           select 1 from containers lc
           join container_leases l on l.container_id = lc.id
           where lc.release_id = r.id and lc.state = 'ready' and lc.purpose = 'serve'
       )::bool as leased,
       c.pending::int as pending,
       c.starting::int as starting,
       c.ready::int as ready,
       c.draining::int as draining,
       c.warm::int as warm
from batch
join releases r on r.id = batch.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
join workspaces ws on ws.id = a.workspace_id
left join pod_states s on s.workload_id = w.id
left join stalled on stalled.workload_id = w.id
join release_shapes shape on shape.id = r.id
cross join lateral (
    select count(*) filter (where c.state = 'pending') as pending,
           count(*) filter (where c.state = 'starting') as starting,
           count(*) filter (where c.state = 'ready') as ready,
           count(*) filter (where c.state = 'draining') as draining,
           count(*) filter (where c.state = 'starting' or (c.state = 'ready' and (
               c.keep_warm_seconds is null or c.active_until is null or c.active_until > now()
               or exists (
                   select 1 from container_leases l
                   where l.container_id = c.id and l.expires_at + make_interval(secs => c.keep_warm_seconds) > now()
               )))) as warm
    from containers c where c.release_id = r.id and c.state <> 'stopped' and c.purpose = 'serve'
) c
order by r.id;

-- name: DrainExcessContainers :many
update containers
set state = 'draining', drain_started_at = now(), exit_message = 'demand ended'
where id in (
    select d.id from containers d
    where d.release_id = @release_id::uuid and d.purpose = 'serve' and d.state in ('starting', 'ready')
    order by (d.state = 'ready' and d.keep_warm_seconds is not null and d.active_until < now()
              and not exists (
                  select 1 from container_leases l
                  where l.container_id = d.id and l.expires_at + make_interval(secs => d.keep_warm_seconds) > now()
              )) desc,
             d.created_at desc, d.id desc
    limit @count
    for update skip locked
)
  and state in ('starting', 'ready')
returning id, host_id;

-- name: SettledDatabaseRoles :many
select r.id as release_id, coalesce(root.primary_id <> node.id, false)::bool as standby
from releases r
join databases node on node.workload_id = r.workload_id and node.deleted_at is null
join databases root on root.id = coalesce(node.replica_of, node.id)
where r.id = any(@release_ids::uuid[])
order by root.id
for share of root;

-- name: SetServeContainersRateClass :exec
update containers set rate_class = @rate_class
where workload_id = @workload_id and state <> 'stopped' and purpose = 'serve' and rate_class <> @rate_class;

-- name: LockWorkload :exec
select 1 from workloads where id = @id for update;

-- name: PodWorkload :one
select w.id, w.name, w.kind, w.desired_state, a.name as app_name, a.state as app_state, w.active_release_id,
       (jsonb_array_length(coalesce(r.spec -> 'disks', '[]'::jsonb)) > 0)::bool as has_disks,
       coalesce((r.spec ->> 'keep_warm_seconds')::int = -1, false)::bool as always_on
from workloads w
join apps a on a.id = w.app_id
left join releases r on r.id = w.active_release_id
where w.id = @id and a.workspace_id = @workspace_id;

-- name: SetPodReplicas :exec
insert into pod_states (workload_id, replicas) values (@workload_id, @replicas)
on conflict (workload_id) do update set replicas = excluded.replicas;

-- name: WakePod :exec
insert into pod_states (workload_id, woken_at, parked) values (@workload_id, now(), false)
on conflict (workload_id) do update set woken_at = now(), parked = false;

-- name: MeetPodWake :exec
update pod_states set woken_at = null where workload_id = @workload_id;

-- name: EndWakeOfContainer :exec
update pod_states s set woken_at = null
from containers c
where c.id = @container_id and c.purpose = 'serve' and s.workload_id = c.workload_id and s.woken_at is not null;

-- name: ParkPod :exec
insert into pod_states (workload_id, woken_at, parked) values (@workload_id, null, true)
on conflict (workload_id) do update set woken_at = null, parked = true, replicas = null;

-- name: PodState :one
select replicas, woken_at, parked from pod_states where workload_id = @workload_id;

-- name: DrainServeContainersOfWorkload :many
update containers
set state = 'draining', drain_started_at = now(), exit_message = 'stopped by request'
where workload_id = @workload_id::uuid and purpose = 'serve' and state in ('starting', 'ready')
returning id, host_id;

-- name: StopPendingServeContainersOfWorkload :many
update containers
set state = 'stopped', stop_reason = 'stopped', exit_message = 'stopped by request', stopped_at = now()
where workload_id = @workload_id::uuid and purpose = 'serve' and state = 'pending'
returning id;

-- name: ContainerRoute :one
select c.id, c.host_id, c.state, c.purpose, c.exposed_ports, c.workspace_id, ws.name as workspace_name,
       w.id as workload_id, w.app_id, w.kind, a.name as app_name, a.system, r.spec,
       c.created_by_container
from containers c
join releases r on r.id = c.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
join workspaces ws on ws.id = c.workspace_id
where c.id = @id;

-- name: ContainerSystem :one
select a.system
from containers c
join workloads w on w.id = c.workload_id
join apps a on a.id = w.app_id
where c.id = @id and c.workspace_id = @workspace_id;

-- name: PodRelease :one
select r.id, r.workload_id, w.app_id, w.name, w.kind, a.name as app_name, a.workspace_id, ws.name as workspace_name, r.spec,
       w.desired_state, a.state as app_state
from releases r
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
join workspaces ws on ws.id = a.workspace_id
where r.id = @id and w.kind in ('pod', 'sandbox');

-- name: SetContainerNetwork :one
update containers
set block_network = @block_network, allow_list = @allow_list::text[], network_version = network_version + 1
where id = @id and workspace_id = @workspace_id and state <> 'stopped'
returning host_id, block_network, allow_list, network_version;

-- name: ContainerNetworkApplied :one
select state, network_applied_version, network_error from containers where id = @id;

-- name: RecordNetworkApplied :one
update containers set network_applied_version = @version, network_error = sqlc.narg('error')
where id = @id and host_id = @host_id and network_applied_version < @version
returning id;

-- name: ContainerNetwork :one
select block_network, allow_list from containers where id = @id and workspace_id = @workspace_id;

-- name: NetworkPoliciesOnHost :many
select id, block_network, allow_list, network_version from containers
where host_id = @host_id and state in ('starting', 'ready', 'draining') and network_version > 0
order by id;

-- name: ExposePort :one
update containers
set exposed_ports = case when @port::int = any(exposed_ports) then exposed_ports else array_append(exposed_ports, @port::int) end
where id = @id and workspace_id = @workspace_id and state <> 'stopped'
returning exposed_ports;

-- name: ListSandboxes :many
select c.id, c.release_id::uuid as release_id, a.name as app_name, w.name as workload_name, c.state, c.stop_reason,
       c.created_at, c.ready_at, c.stopped_at, r.spec
from containers c
join releases r on r.id = c.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where c.workspace_id = @workspace_id and c.purpose = 'instance' and w.kind = 'sandbox' and c.id < @before
  and (sqlc.narg('app')::text is null or a.name = sqlc.narg('app'))
  and (sqlc.narg('search')::text is null
       or strpos(lower(w.name), sqlc.narg('search')::text) > 0
       or strpos(a.name, sqlc.narg('search')::text) > 0
       or strpos(c.id::text, sqlc.narg('search')::text) > 0)
order by c.id desc
limit @max_rows;

-- name: SandboxStats :one
select count(*) filter (where c.state in ('pending', 'starting', 'ready', 'draining'))::int as concurrent,
       count(*)::int as total_created,
       count(*) filter (where c.created_at > now() - interval '24 hours')::int as created_day,
       count(*) filter (where c.state in ('pending', 'starting'))::int as pending,
       count(*) filter (where c.state = 'ready')::int as running,
       count(*) filter (where c.state = 'draining')::int as stopping,
       count(*) filter (where c.state = 'stopped' and c.stop_reason in ('stopped', 'exited'))::int as stopped,
       count(*) filter (where c.state = 'stopped' and c.stop_reason not in ('stopped', 'exited'))::int as failed
from containers c
join workloads w on w.id = c.workload_id
join apps a on a.id = w.app_id
where c.workspace_id = @workspace_id and c.purpose = 'instance' and w.kind = 'sandbox'
  and (sqlc.narg('app')::text is null or a.name = sqlc.narg('app'));

-- name: SandboxCreatedDays :many
select (date_trunc('day', c.created_at at time zone 'UTC') at time zone 'UTC')::timestamptz as day, count(*)::int as created
from containers c
join workloads w on w.id = c.workload_id
join apps a on a.id = w.app_id
where c.workspace_id = @workspace_id and c.purpose = 'instance' and w.kind = 'sandbox' and c.created_at > now() - interval '30 days'
  and (sqlc.narg('app')::text is null or a.name = sqlc.narg('app'))
group by 1
order by 1;

-- name: ContainerReleaseOf :one
select release_id::uuid as release_id from containers where id = @id and release_id is not null;

-- name: StopUnservedPendingInstances :many
update containers c
set state = 'stopped', stop_reason = 'stopped', exit_message = 'the workload stopped', stopped_at = now()
from releases r
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
join workspaces ws on ws.id = a.workspace_id
where r.id = c.release_id and c.purpose <> 'serve' and c.state = 'pending'
  and (w.desired_state <> 'active' or a.state <> 'active' or ws.state <> 'active')
returning c.id;

-- name: DrainUnservedInstances :many
update containers c
set state = 'draining', drain_started_at = now(), exit_message = 'the workload stopped'
from releases r
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
join workspaces ws on ws.id = a.workspace_id
where r.id = c.release_id and c.purpose <> 'serve' and c.state in ('starting', 'ready')
  and (w.desired_state <> 'active' or a.state <> 'active' or ws.state <> 'active')
returning c.id, c.host_id;
