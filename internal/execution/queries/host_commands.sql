-- name: StartingContainersOnHost :many
select c.id, c.workspace_id, w.name as workspace_name, c.slots, c.cpu_millis, c.memory_bytes,
       r.spec, release_mounters(r.spec) as mounters, r.source_sha256, p.changes_sha256, c.purpose, c.command, c.block_network, c.allow_list,
       r.workload_id, wl.kind as workload_kind, c.traceparent, c.assigned_at,
       (d.id is not null)::bool as database, coalesce(d.engine, '')::text as database_engine,
       coalesce(d.major_version, 0)::integer as database_major_version, coalesce(root.engine_uid, 0)::integer as database_engine_uid,
       (d.block_volume_id is not null)::bool as database_volume, coalesce(h.instance_type, '')::text as host_instance_type,
       coalesce(v.iops, 0)::bigint as volume_iops, coalesce(v.throughput, 0)::bigint as volume_throughput
from containers c
join hosts h on h.id = c.host_id
join releases r on r.id = c.release_id
join workloads wl on wl.id = r.workload_id
join workspaces w on w.id = c.workspace_id
left join previews p on p.release_id = r.id
left join databases d on d.workload_id = r.workload_id
left join databases root on root.id = coalesce(d.replica_of, d.id)
left join block_volumes v on v.id = d.block_volume_id
where c.host_id = @host_id and c.state = 'starting'
order by c.id;

-- name: ContainersToChangeOnHost :many
select c.id, c.workspace_id, r.source_sha256, p.changes_sha256::bytea as changes_sha256, r.spec
from containers c
join previews p on p.release_id = c.release_id
join releases r on r.id = c.release_id
where c.host_id = @host_id and c.state = 'ready' and c.purpose = 'serve'
  and p.changes_sha256 is not null and p.changes_sha256 is distinct from c.changes_sha256
order by c.id;

-- name: IdleDrainingContainersOnHost :many
select c.id,
       (case when coalesce(r.spec ? 'http', false) then coalesce((r.spec ->> 'timeout_seconds')::int, 0)
             when database_of(c.workload_id) is not null then @database_grace_seconds::int
             else 0 end)::int as grace_seconds
from containers c
left join releases r on r.id = c.release_id
where c.host_id = @host_id and c.state = 'draining'
  and not exists (select 1 from attempts a where a.container_id = c.id and a.state = 'running')
order by c.id;

-- name: EndedAttemptsOnHost :many
select a.id, a.container_id
from containers c
join attempts a on a.container_id = c.id
where c.host_id = @host_id and c.state in ('ready', 'draining')
  and a.state in ('cancelled', 'timed_out', 'lost')
  and a.finished_at > now() - make_interval(secs => @within_seconds::float8)
order by a.id;

-- name: LiveImagesOnHost :many
select distinct image_reference::text
from containers
where host_id = @host_id and state <> 'stopped' and image_reference is not null
order by 1;

-- name: RecordImageReference :execrows
update containers set image_reference = @reference
where id = @id and host_id = @host_id and state = 'starting';

-- name: ContainerWorkload :one
select workspace_id, workload_id::uuid as workload_id from containers
where id = @id and host_id = @host_id and state <> 'stopped' and workload_id is not null;

-- name: VolumePeers :many
select h.peer_address
from containers c
join hosts h on h.id = c.host_id and h.state = 'online' and h.peer_address <> '' and not h.database_pool
  and h.region = (select me.region from hosts me where me.id = @host_id)
where c.workspace_id = @workspace_id and c.state <> 'stopped' and c.host_id <> @host_id
group by h.id
order by max(c.created_at) desc
limit @max_peers;

-- name: ContainerImage :one
select workspace_id, image_reference::text as reference from containers
where id = @id and host_id = @host_id and state <> 'stopped' and image_reference is not null;

-- name: PodDialers :many
select c.id, c.workspace_id, (reaches_pods(c) and not in_system_app(c))::bool as reaches_pods,
       root.id as cluster
from containers c
left join databases root on reaches_pods(c) and root.id = database_root(c.workload_id)
where c.host_id = @host_id and c.state <> 'stopped'
order by c.workspace_id, root.id nulls first, c.id;

-- name: PodConnection :one
select c.workspace_id,
       (reaches_pods(c) and (not in_system_app(c)
            or (p.alias is not null and database_root(c.workload_id) = database_root(p.workload_id))))::bool as reaches_pods,
       r.workload_id, r.id as release_id, r.spec
from containers c
join pod_addresses p on p.workspace_id = c.workspace_id and p.index = @index
join workloads w on w.id = p.workload_id and w.kind = 'pod' and w.desired_state = 'active'
join apps a on a.id = w.app_id and a.state = 'active' and a.system = (p.alias is not null)
join releases r on r.id = w.active_release_id
where c.id = @id and c.host_id = @host_id and c.state <> 'stopped';

-- name: InternalPods :many
select a.workspace_id, a.name as app, coalesce(p.alias, w.name)::text as name, p.index, root.id as cluster
from pod_addresses p
join workloads w on w.id = p.workload_id
join apps a on a.id = w.app_id
left join databases root on p.alias is not null and root.id = database_root(p.workload_id)
where p.workspace_id = any(@workspaces::uuid[])
  and w.kind = 'pod' and w.desired_state = 'active' and a.state = 'active' and w.active_release_id is not null
  and a.system = (p.alias is not null)
order by a.workspace_id, p.index;

-- name: LockPodAddresses :exec
select pg_advisory_xact_lock(hashtextextended('pod-addresses:' || cast(@workspace_id::uuid as text), 0));

-- name: AssignPodAddresses :one
with wanted as (
    select w.id,
           coalesce((select max(used.index) from pod_addresses used where used.workspace_id = @workspace_id), 0)
               + row_number() over (order by w.id) as index
    from workloads w
    join apps a on a.id = w.app_id
    where a.workspace_id = @workspace_id and a.state = 'active' and not a.system
      and w.kind = 'pod' and w.desired_state = 'active'
      and not exists (select 1 from pod_addresses p where p.workload_id = w.id and p.alias is null)
), assigned as (
    insert into pod_addresses (workspace_id, index, workload_id)
    select @workspace_id, wanted.index, wanted.id from wanted where wanted.index <= @last_index::int
    returning 1
)
select ((select count(*) from wanted) - (select count(*) from assigned))::int as unassigned;

-- name: PodAlias :one
select p.workload_id, (w.desired_state <> 'deleted')::bool as live
from pod_addresses p
join workloads w on w.id = p.workload_id
where p.workspace_id = @workspace_id and p.alias = @alias::text;

-- name: NextPodIndex :one
select (coalesce(max(index), 0) + 1)::int from pod_addresses where workspace_id = @workspace_id;

-- name: InsertPodAlias :execrows
insert into pod_addresses (workspace_id, index, workload_id, alias)
select a.workspace_id, @index, w.id, @alias::text
from workloads w
join apps a on a.id = w.app_id
where w.id = @workload_id and a.workspace_id = @workspace_id and a.system and w.kind = 'pod' and w.desired_state <> 'deleted';

-- name: MovePodAlias :execrows
update pod_addresses p set workload_id = w.id
from workloads w
join apps a on a.id = w.app_id
where p.workspace_id = @workspace_id and p.alias = @alias::text
  and w.id = @workload_id and a.workspace_id = p.workspace_id and a.system and w.kind = 'pod' and w.desired_state <> 'deleted'
  and a.id = (select held.app_id from workloads held where held.id = p.workload_id);

-- name: PublishPodAlias :one
update pod_addresses set public_id = coalesce(public_id, gen_random_uuid())
where workspace_id = @workspace_id and alias = @alias::text
returning public_id::uuid;

-- name: UnpublishPodAlias :exec
update pod_addresses set public_id = null
where workspace_id = @workspace_id and alias = @alias::text and public_id is not null;

-- name: PublishedPod :one
select p.workspace_id, w.app_id, r.workload_id, r.id as release_id, r.spec
from pod_addresses p
join workloads w on w.id = p.workload_id and w.kind = 'pod' and w.desired_state = 'active'
join apps a on a.id = w.app_id and a.state = 'active' and a.system
join releases r on r.id = w.active_release_id
where p.public_id = @public_id::uuid and p.alias is not null;

-- name: HostsOfWorkspace :many
select distinct host_id::uuid as host_id from containers
where workspace_id = @workspace_id and state <> 'stopped' and host_id is not null;

-- name: PodEndpoint :one
select t.pod_address::text as pod_address, t.pod_certificate
from hosts t
join hosts me on me.id = @from_host
where t.id = @to_host and t.state = 'online'
  and t.pod_address is not null and t.pod_certificate is not null
  and me.kind <> 'machine' and t.kind = me.kind
  and t.connection_id is not distinct from me.connection_id and t.region = me.region;

-- name: HoldPodConnections :exec
insert into container_leases (container_id, holder_id, expires_at)
select c.id, @host_id, now() + make_interval(secs => @ttl_seconds::float8)
from containers c
where c.id = any(@container_ids::uuid[]) and c.host_id = @host_id and c.state <> 'stopped'
on conflict (container_id, holder_id) do update set expires_at = excluded.expires_at;

-- name: EndPodConnections :exec
update container_leases set expires_at = now()
where holder_id = @host_id and expires_at > now() and not (container_id = any(@container_ids::uuid[]));
