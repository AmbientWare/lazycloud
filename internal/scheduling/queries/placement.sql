-- name: TryPlacementLock :one
-- Serializes placers for the rest of the transaction, so the capacity
-- snapshot stays exact until the assignments commit.
select pg_try_advisory_xact_lock(hashtextextended('placement', 0))::bool;

-- name: PendingContainers :many
select q.id, q.workspace_id, q.release_id, q.cpu_millis, q.memory_bytes, q.connection_id,
       q.machine, q.database_id,
       coalesce(r.spec -> 'placement' ->> 'region', '')::text as region,
       coalesce(r.spec -> 'placement' ->> 'availability_zone', '')::text as zone,
       coalesce(dp.spot, (r.spec -> 'placement' ->> 'preemptible')::boolean, true)::bool as preemptible,
       array(select jsonb_array_elements_text(coalesce(r.spec -> 'resources' -> 'gpu', build_gpus(q.image_build_id), '[]'::jsonb)))::text[] as gpus,
       coalesce((r.spec -> 'resources' ->> 'gpu_count')::int, 0)::int as gpu_count,
       jsonb_array_length(coalesce(r.spec -> 'disks', '[]'::jsonb))::int as disks,
       (select hc.host_id
        from disks d
        join containers hc on hc.id = d.holder_container_id
        where d.workspace_id = q.workspace_id and d.state = 'active'
          and d.name in (select jsonb_array_elements(r.spec -> 'disks') ->> 'name')
          and (d.released_at is null or d.released_at > now() - make_interval(secs => @disk_warm_seconds::float8))
        order by d.released_at desc nulls first
        limit 1) as warm_disk_host,
       q.bought, sb.region as read_region, coalesce(vb.bytes, 0)::bigint as read_bytes,
       coalesce(q.purpose = 'serve' and release_packs(r.spec), false)::bool as packs,
       coalesce(ms.processor, '')::text as processor
from (
    select p.id, p.workspace_id, p.release_id, p.image_build_id, p.purpose, p.cpu_millis, p.memory_bytes, p.connection_id,
           p.machine, p.database_id, p.bought, p.turn, p.created_at, p.snapshot_id
    from (
        select c.id, c.workspace_id, c.release_id, c.image_build_id, c.purpose, c.cpu_millis, c.memory_bytes, c.created_at, c.snapshot_id,
               cw.connection_id, c.capacity_host_id as bought, db.id as database_id,
               coalesce(r.spec -> 'placement' ->> 'machine', '')::text as machine,
               row_number() over (partition by c.workspace_id order by c.created_at, c.id) as turn
        from containers c
        left join releases r on r.id = c.release_id
        left join image_builds b on b.id = c.image_build_id
        left join workspaces cw on cw.id = c.workspace_id and b.mirror is not true
        left join databases db on db.id = database_of(c.workload_id)
        where c.state = 'pending'
          and (c.gpu_count > 0 or db.id is not null
               or c.cpu_millis <= @max_free_cpu_millis and c.memory_bytes <= @max_free_memory_bytes)
    ) p
    where (case
               when p.machine <> '' then 'machine:' || p.workspace_id::text || ':' || p.machine
               when p.connection_id is not null then 'connection:' || p.connection_id::text
               else 'platform'
           end) = any(@targets::text[])
    order by p.turn, p.created_at, p.id
    limit @batch_size
) q
left join releases r on r.id = q.release_id
left join memory_snapshots ms on ms.id = q.snapshot_id
cross join lateral (select volume_read_bytes(q.workspace_id, r.spec -> 'volumes') as bytes) vb
left join workspace_buckets sb on sb.workspace_id = q.workspace_id and vb.bytes is not null
left join database_places dp on dp.database_id = q.database_id
order by q.turn, q.created_at, q.id;

-- name: PackedContainers :many
-- The live CPU containers on the fleet GPU hosts given, which GPU work
-- placed there evicts for room: idle ones first, then the busy ones whose
-- oldest running attempt started latest, which lose the least work.
select c.id, c.host_id::uuid as host_id, c.cpu_millis, c.memory_bytes
from containers c
join hosts h on h.id = c.host_id
left join lateral (
    select min(a.started_at) as started_at from attempts a where a.container_id = c.id and a.state = 'running'
) run on true
where c.host_id = any(@host_ids::uuid[]) and c.state <> 'stopped' and packed(h.provider, h.gpu_count, c.gpu_count)
order by c.host_id, run.started_at is not null, run.started_at desc, c.id;

-- name: AssignContainers :many
with online as (
    select h.id, h.kind, h.gpu_type, h.database_pool, h.agent_features from hosts h
    where h.id = any(@host_ids::uuid[]) and h.state = 'online' and h.phase = 'ready'
      and h.capacity_state = 'available'
    for share of h
)
update containers c
set state = 'starting', host_id = a.host_id, assigned_at = now(), capacity_wait = null,
    gpu_type = case when c.gpu_count > 0 then online.gpu_type else '' end,
    billing_owner = case online.kind
        when 'connection' then 'connected_cloud'
        when 'machine' then 'self_hosted'
        else 'platform_fleet'
    end
from (select unnest(@ids::uuid[]) as id, unnest(@host_ids::uuid[]) as host_id) a
join online on online.id = a.host_id
where c.id = a.id and c.state = 'pending'
  and online.database_pool = (database_of(c.workload_id) is not null)
  and (not online.database_pool or (c.capacity_host_id = online.id and @database_feature::text = any(online.agent_features)))
returning c.id, c.host_id, c.release_id, c.created_at, c.traceparent;
