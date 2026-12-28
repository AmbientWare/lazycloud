-- name: AvailableCapacity :many
select h.id,
       h.kind,
       h.provider,
       h.connection_id,
       h.name,
       h.region,
       h.availability_zone,
       h.availability_zone_id as zone_id,
       h.market,
       h.gpu_type,
       h.gpu_count,
       coalesce(h.processor, '')::text as processor,
       h.cpu_millis,
       h.memory_bytes,
       (h.cpu_millis - coalesce(used.cpu, 0))::bigint as free_cpu_millis,
       (h.memory_bytes - coalesce(used.memory, 0))::bigint as free_memory_bytes,
       (h.gpu_count - coalesce(used.gpus, 0))::int as free_gpus,
       (h.disk_slots - coalesce(used.disks, 0))::int as free_disk_slots,
       (h.hands_back_at is not null)::bool as hands_back,
       h.database_pool,
       coalesce(used.packed_cpu, 0)::bigint as packed_cpu_millis, coalesce(used.packed_memory, 0)::bigint as packed_memory_bytes,
       array(select hw.workspace_id from host_workspaces hw where hw.host_id = h.id order by hw.workspace_id)::uuid[] as workspaces
from hosts h
left join lateral (
    select sum(c.cpu_millis) as cpu, sum(c.memory_bytes) as memory,
           sum(c.gpu_count) as gpus,
           sum(jsonb_array_length(coalesce(r.spec -> 'disks', '[]'::jsonb))) as disks,
           sum(c.cpu_millis) filter (where packed(h.provider, h.gpu_count, c.gpu_count)) as packed_cpu,
           sum(c.memory_bytes) filter (where packed(h.provider, h.gpu_count, c.gpu_count)) as packed_memory
    from containers c
    left join releases r on r.id = c.release_id
    where c.host_id = h.id and c.state <> 'stopped'
) used on true
where h.state = 'online'
  and h.phase = 'ready'
  and h.capacity_state = 'available'
  and h.last_seen_at >= now() - make_interval(secs => @timeout_seconds::float8)
order by h.id;
