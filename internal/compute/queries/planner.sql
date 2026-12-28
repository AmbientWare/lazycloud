-- name: LockFleet :one
-- One planning pass at a time, so two never buy for the same shortfall.
select pg_try_advisory_xact_lock(hashtextextended('capacity', 0))::bool as locked, now()::timestamptz as now;

-- name: PlannerHosts :many
select h.id, h.kind, h.connection_id, h.phase, h.phase_at, h.state, h.capacity_state,
       h.last_seen_at, h.session_epoch, h.region, h.availability_zone, h.availability_zone_id, h.instance_type,
       h.market, h.gpu_type, h.gpu_count, coalesce(h.processor, '')::text as processor, h.cpu_millis, h.memory_bytes, h.hourly_micros,
       h.interruption_at, h.reserve_mode, h.hibernation_configured, h.spot_request_id, h.image_evidence,
       h.prepared_agent_version, h.rollout_bucket, h.updating_until, h.replaces,
       h.rightsize_refused_at, h.hands_back_at, h.stopped_at, h.database_pool,
       coalesce(h.start_refused_at > now() - make_interval(secs => @cooldown_seconds::float8), false)::bool as start_refused,
       coalesce(used.cpu, 0)::bigint as used_cpu, coalesce(used.memory, 0)::bigint as used_memory,
       coalesce(used.gpus, 0)::int as used_gpus, coalesce(used.containers, 0)::int as containers,
       coalesce(used.disks, 0)::int as used_disks,
       coalesce(used.stays, false)::bool as stays,
       coalesce(used.packed_cpu, 0)::bigint as packed_cpu, coalesce(used.packed_memory, 0)::bigint as packed_memory,
       coalesce(used.packed_ids, '{}')::uuid[] as packed_ids,
       coalesce(used.move_cpu, '{}')::bigint[] as move_cpu, coalesce(used.move_memory, '{}')::bigint[] as move_memory,
       coalesce(used.move_gpu_count, '{}')::int[] as move_gpu_count, coalesce(used.move_gpus, '{}')::text[] as move_gpus,
       coalesce(used.move_region, '{}')::text[] as move_region,
       (case when h.database_pool then (
           select count(*) from (
               select v.id from block_volumes v where v.attach_host_id = h.id
               union
               select d.block_volume_id from containers c
               join databases d on d.workload_id = c.workload_id
               where c.host_id = h.id and c.state <> 'stopped' and d.block_volume_id is not null
           ) held
       ) else 0 end)::int as block_volumes
from hosts h
left join lateral (
    select sum(c.cpu_millis) as cpu, sum(c.memory_bytes) as memory,
           sum(c.gpu_count) as gpus,
           sum(c.cpu_millis) filter (where p.packed) as packed_cpu, sum(c.memory_bytes) filter (where p.packed) as packed_memory,
           array_agg(c.id order by c.id) filter (where p.packed) as packed_ids,
           bool_or(not m.moves) as stays,
           array_agg(c.cpu_millis) filter (where m.moves) as move_cpu,
           array_agg(c.memory_bytes) filter (where m.moves) as move_memory,
           array_agg(c.gpu_count) filter (where m.moves) as move_gpu_count,
           array_agg(array_to_string(array(select jsonb_array_elements_text(coalesce(r.spec -> 'resources' -> 'gpu', '[]'::jsonb))), ','))
               filter (where m.moves) as move_gpus,
           array_agg(coalesce(r.spec -> 'placement' ->> 'region', '')) filter (where m.moves) as move_region,
           sum(jsonb_array_length(coalesce(r.spec -> 'disks', '[]'::jsonb))) as disks,
           count(*) filter (where not p.packed) as containers
    from containers c
    left join releases r on r.id = c.release_id
    cross join lateral (select coalesce(c.purpose = 'serve' and release_moves(r.spec), false) as moves) m
    cross join lateral (select packed(h.provider, h.gpu_count, c.gpu_count) as packed) p
    where c.host_id = h.id and c.state <> 'stopped'
) used on true
where h.provider = 'aws' and h.phase not in ('deleted', 'failed')
order by h.id;

-- name: PendingDemand :many
with batch as (
    select c.id, c.workspace_id, c.release_id, c.workload_id, c.image_build_id, c.cpu_millis, c.memory_bytes, c.capacity_host_id,
           c.traceparent, c.purpose, c.created_at, c.snapshot_id
    from containers c
    where c.state = 'pending'
    order by c.created_at
    limit @batch_size
)
select ws.connection_id, b.cpu_millis, b.memory_bytes,
       coalesce(r.spec -> 'placement' ->> 'machine', '')::text as machine,
       coalesce(r.spec -> 'placement' ->> 'region', '')::text as region,
       coalesce(r.spec -> 'placement' ->> 'availability_zone', '')::text as zone,
       coalesce(dp.spot, (r.spec -> 'placement' ->> 'preemptible')::boolean, true)::bool as preemptible,
       coalesce(r.spec -> 'resources' -> 'gpu', build_gpus(b.image_build_id), '[]'::jsonb)::jsonb as gpus,
       coalesce((r.spec -> 'resources' ->> 'gpu_count')::int, 0)::int as gpu_count,
       jsonb_array_length(coalesce(r.spec -> 'disks', '[]'::jsonb))::int as disks,
       sb.region as read_region, coalesce(vb.bytes, 0)::bigint as read_bytes,
       coalesce(b.purpose = 'serve' and release_packs(r.spec), false)::bool as packs,
       coalesce(ms.processor, '')::text as processor,
       (d.id is not null)::bool as database,
       coalesce(r.spec -> 'pod' -> 'database' ->> 'size', '')::text as database_size,
       coalesce(dp.region, '')::text as database_region,
       coalesce(dp.zone, '')::text as database_zone,
       coalesce(dp.avoid_zone, '')::text as database_avoid_zone,
       array_agg(b.id order by b.id)::uuid[] as ids,
       array_agg(coalesce(b.capacity_host_id, '00000000-0000-0000-0000-000000000000'::uuid) order by b.id)::uuid[]
           as bought,
       array_agg(coalesce(ran.host_id, '00000000-0000-0000-0000-000000000000'::uuid) order by b.id)::uuid[] as ran_on,
       array_agg(d.block_volume_id is not null order by b.id)::bool[] as volumes,
       array_agg(coalesce(v.attach_host_id, '00000000-0000-0000-0000-000000000000'::uuid) order by b.id)::uuid[] as attached,
       array_agg(coalesce(b.traceparent, '') order by b.id)::text[] as traceparents,
       array_agg(b.created_at order by b.id)::timestamptz[] as created
from batch b
left join image_builds ib on ib.id = b.image_build_id
left join workspaces ws on ws.id = b.workspace_id and ib.mirror is not true
left join releases r on r.id = b.release_id
left join memory_snapshots ms on ms.id = b.snapshot_id
cross join lateral (select volume_read_bytes(b.workspace_id, r.spec -> 'volumes') as bytes) vb
left join workspace_buckets sb on sb.workspace_id = b.workspace_id and vb.bytes is not null
left join databases d on d.workload_id = b.workload_id
left join database_places dp on dp.database_id = d.id
left join block_volumes v on v.id = d.block_volume_id
left join lateral (
    select c.host_id from containers c
    where d.id is not null and c.workload_id = b.workload_id and c.id <> b.id and c.host_id is not null
    order by c.id desc limit 1
) ran on true
where d.deleted_at is null
group by 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19
order by 4, 5, 6, 2 desc, 3 desc;

-- name: PoolHostsHeld :many
select c.capacity_host_id::uuid as host_id, c.id, coalesce(r.spec -> 'pod' -> 'database' ->> 'size', '')::text as size,
       (d.block_volume_id is not null)::bool as volume,
       coalesce(v.attach_host_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid as attached
from containers c
join hosts h on h.id = c.capacity_host_id
join releases r on r.id = c.release_id
left join databases d on d.workload_id = c.workload_id
left join block_volumes v on v.id = d.block_volume_id
where c.state = 'pending' and h.database_pool and h.phase in ('requested', 'provisioning', 'booting', 'joining', 'ready');

-- name: PoolLaunchFailures :many
select h.instance_type, h.region, h.availability_zone, h.market::text as market, count(*)::int as failures,
       max(h.phase_at)::timestamptz as failed_at,
       (array_agg(h.id order by h.phase_at desc))[1]::uuid as host_id,
       (array_agg(h.failure order by h.phase_at desc))[1]::text as failure,
       (array_agg(h.phase_message order by h.phase_at desc))[1]::text as message
from hosts h
where h.database_pool and h.failure is not null and h.phase in ('terminating', 'failed')
  and h.phase_at > now() - make_interval(secs => @window_seconds::float8)
  and not exists (select 1 from containers c where c.host_id = h.id)
  and not exists (
      select 1 from hosts g
      where g.database_pool and g.instance_type = h.instance_type and g.region = h.region
        and g.availability_zone = h.availability_zone and g.market = h.market and g.id > h.id
        and exists (select 1 from containers c where c.host_id = g.id)
  )
group by h.instance_type, h.region, h.availability_zone, h.market;

-- name: PoolSpotReclaims :many
select h.instance_type, h.region, h.availability_zone
from hosts h
where h.database_pool and h.market = 'spot'
  and h.interruption_at > now() - make_interval(secs => @window_seconds::float8)
group by h.instance_type, h.region, h.availability_zone
having count(*) >= @min_reclaims::int;

-- name: PoolSpotSeekers :many
select c.id, ws.connection_id, c.created_at, coalesce(dp.spot, false)::bool as seeks, c.spot_held_at,
       coalesce(r.spec -> 'placement' ->> 'region', '')::text as region,
       coalesce(r.spec -> 'pod' -> 'database' ->> 'size', '')::text as size,
       (d.block_volume_id is not null)::bool as volume,
       coalesce(dp.region, '')::text as database_region,
       coalesce(dp.zone, '')::text as database_zone,
       coalesce(dp.avoid_zone, '')::text as database_avoid_zone
from hosts h
join containers c on c.host_id = h.id and c.state = 'ready'
join releases r on r.id = c.release_id
join workspaces ws on ws.id = c.workspace_id
join databases d on d.workload_id = c.workload_id and d.deleted_at is null
join database_places dp on dp.database_id = d.id
where h.database_pool and h.market = 'on_demand' and h.phase = 'ready'
  and (dp.spot or c.spot_host_id is not null or c.spot_held_at is not null);

-- name: SetSpotHosts :exec
update containers c
set spot_host_id = nullif(w.host, '00000000-0000-0000-0000-000000000000'::uuid),
    spot_held_at = case when w.held_at > 'epoch' then w.held_at end
from (select unnest(@ids::uuid[]) as id, unnest(@hosts::uuid[]) as host, unnest(@held_at::timestamptz[]) as held_at) w
where c.id = w.id
  and (c.spot_host_id is distinct from nullif(w.host, '00000000-0000-0000-0000-000000000000'::uuid)
       or c.spot_held_at is distinct from case when w.held_at > 'epoch' then w.held_at end);

-- name: DatabasesCoolingHosts :many
select d.id as database_id, h.instance_type, h.region, h.availability_zone, h.market::text as market
from databases d
join containers c on c.workload_id = d.workload_id and c.state = 'pending' and c.capacity_wait = 'cooldown'
join hosts h on h.id = c.capacity_host_id and h.database_pool
where d.id = any(@database_ids::uuid[]);

-- name: PoolHostsStopped :many
select h.id as host_id, max(c.stopped_at)::timestamptz as stopped_at
from hosts h
join containers c on c.host_id = h.id
where h.provider = 'aws' and h.database_pool and h.phase = 'ready' and c.stopped_at is not null
group by h.id;


-- name: EndUnplacedHosts :many
update hosts h
set phase = 'terminating', failure = 'unknown', phase_message = @message, phase_at = now(), state = 'retired',
    token_hash = null, updated_at = now()
where h.id = any(@ids::uuid[]) and h.phase = 'ready'
  and not exists (select 1 from containers c where c.host_id = h.id and c.state <> 'stopped')
returning h.id;

-- name: RecentShapes :many
with recent as (
    select c.id, c.created_at, c.cpu_millis, c.memory_bytes, c.gpu_count, c.gpu_type, c.rate_class,
           coalesce(case when c.billing_owner = 'connected_cloud' then ws.connection_id::text end, 'platform') as owner,
           coalesce(jsonb_array_length(r.spec -> 'disks'), 0) as disks,
           coalesce(volume_read_bytes(c.workspace_id, r.spec -> 'volumes'), 0) as read_bytes
    from (
        select c.id, c.created_at, c.cpu_millis, c.memory_bytes, c.gpu_count, c.gpu_type, c.rate_class, c.billing_owner, c.assigned_at,
               c.release_id, c.workspace_id
        from containers c
        where c.id > (select uuidv7(- make_interval(secs => @window_seconds::float8)))
          and not exists (select 1 from databases d where d.workload_id = c.workload_id)
        order by c.id desc
        limit @sample_size
    ) c
    left join releases r on r.id = c.release_id
    left join workspaces ws on ws.id = c.workspace_id
    where c.billing_owner <> 'self_hosted' and c.assigned_at is not null
), arrivals as (
    select 'burst'::text as kind, id, owner, (rate_class in ('auto', 'pinned'))::bool as preemptible, gpu_type,
           cpu_millis, memory_bytes, gpu_count, created_at
    from recent
    where id > (select uuidv7(- make_interval(secs => @warm_seconds::float8)))
    union all
    select 'arrived', id, owner, true, '', cpu_millis, memory_bytes, gpu_count, created_at
    from recent
    where gpu_count = 0 and rate_class in ('auto', 'pinned')
      and id > (select uuidv7(- make_interval(secs => @arrival_seconds::float8)))
), batches as (
    select kind, owner, preemptible, gpu_type, sum(cpu_millis) as cpu, sum(memory_bytes) as memory, sum(gpu_count) as gpus
    from (
        select kind, owner, preemptible, gpu_type, cpu_millis, memory_bytes, gpu_count, run,
               floor(extract(epoch from created_at - min(created_at) over (partition by kind, owner, preemptible, gpu_type, run))
                     / @batch_max_seconds::float8) as part
        from (
            select kind, owner, preemptible, gpu_type, cpu_millis, memory_bytes, gpu_count, created_at,
                   count(*) filter (where opens) over (partition by kind, owner, preemptible, gpu_type order by created_at, id) as run
            from (
                select kind, id, owner, preemptible, gpu_type, cpu_millis, memory_bytes, gpu_count, created_at,
                       coalesce(created_at - lag(created_at) over (partition by kind, owner, preemptible, gpu_type order by created_at, id),
                                interval '1 day') >= make_interval(secs => @batch_quiet_seconds::float8) as opens
                from arrivals
            ) gaps
        ) runs
    ) parts
    group by kind, owner, preemptible, gpu_type, run, part
)
select owner::text as owner, 'recent'::text as kind, (rate_class in ('auto', 'pinned'))::bool as preemptible, gpu_type,
       max(cpu_millis)::bigint as cpu_millis, max(memory_bytes)::bigint as memory_bytes, max(gpu_count)::int as gpus,
       max(disks)::int as disks, sum(read_bytes)::bigint as read_bytes, count(*)::int as starts
from recent
group by 1, 3, 4
union all
select owner, 'started', (rate_class in ('auto', 'pinned'))::bool, gpu_type,
       max(cpu_millis)::bigint, max(memory_bytes)::bigint, max(gpu_count)::int, 0, 0, count(*)::int
from recent
where id > (select uuidv7(- make_interval(secs => @warm_seconds::float8)))
group by 1, 3, 4
union all
select owner, 'burst', preemptible, gpu_type, max(cpu)::bigint, max(memory)::bigint, max(gpus)::int, 0, 0, 0
from batches
where kind = 'burst'
group by owner, preemptible, gpu_type
union all
select owner, 'arrived', true, '', (sum(cpu) - max(cpu))::bigint, (sum(memory) - max(memory))::bigint, 0, 0, 0, 0
from batches
where kind = 'arrived'
group by owner
order by 1, 2, 3, 4;

-- name: BatchWaits :many
-- uuidv7 counts from the live clock, so the lookback is moved back to the
-- transaction's now(), which every other time here is measured from.
with sample as (
    select c.created_at, c.workspace_id, c.release_id, c.image_build_id, c.state, c.capacity_host_id, c.billing_owner
    from containers c
    where c.id > (select uuidv7(now() - clock_timestamp() - make_interval(secs => @lookback_seconds::float8)))
      and not exists (select 1 from databases d where d.workload_id = c.workload_id)
    order by c.id desc
    limit @sample_size
), recent as (
    select s.created_at, ws.connection_id
    from sample s
    left join image_builds ib on ib.id = s.image_build_id
    left join workspaces ws on ws.id = s.workspace_id and ib.mirror is not true
    left join releases r on r.id = s.release_id
    where (s.state = 'pending' or s.capacity_host_id is not null) and s.billing_owner <> 'self_hosted'
      and coalesce(r.spec -> 'placement' ->> 'machine', '') = ''
), arrivals as (
    select connection_id, created_at,
           coalesce(created_at - lag(created_at) over (partition by connection_id order by created_at),
                    created_at - (now() - make_interval(secs => @lookback_seconds::float8)))
               >= make_interval(secs => @quiet_seconds::float8) as opens
    from recent
), batch as (
    select connection_id, max(created_at) as newest, max(created_at) filter (where opens) as began
    from arrivals
    group by connection_id
)
select connection_id,
       greatest(extract(epoch from least(newest + make_interval(secs => @quiet_seconds::float8),
                                         began + make_interval(secs => @max_seconds::float8)) - now()), 0)::float8
           as wait_seconds
from batch
where began is not null and (select count(*) from sample) < @sample_size::int
order by connection_id;

-- name: PlannerCooldowns :many
select connection_key, region, availability_zone_id, instance_type, market, until
from capacity_cooldowns
where until > now()
order by connection_key, region, availability_zone_id, instance_type, market;

-- name: FleetMarkets :many
-- The cast gives sqlc a row type apart from the admin FleetMarket.
select market::text as market, plan, generated_at, expires_at
from fleet_markets
order by market;

-- name: InsertRequestedHosts :exec
insert into hosts (id, name, state, kind, provider, connection_id, phase, phase_message, cpu_millis, memory_bytes,
                   gpu_type, gpu_count, processor, region, availability_zone, availability_zone_id, instance_type, market,
                   hourly_micros, reserve_mode, replaces, holds_cpu_millis, holds_memory_bytes, holds_disks, margin_waived,
                   database_pool)
select v.id, 'lazycloud-' || split_part(v.id::text, '-', 5), 'offline', v.kind, 'aws', v.connection_id, 'requested',
       'Waiting for the machine to be launched', v.cpu_millis, v.memory_bytes, v.gpu_type, v.gpu_count, nullif(v.processor, ''), v.region,
       v.availability_zone, v.availability_zone_id, v.instance_type, v.market, v.hourly_micros, v.reserve_mode,
       v.replaces, v.holds_cpu_millis, v.holds_memory_bytes, v.holds_disks, v.margin_waived, v.database_pool
from jsonb_to_recordset(@hosts::jsonb) as v(
    id uuid, kind text, connection_id uuid, cpu_millis bigint, memory_bytes bigint, gpu_type text, gpu_count integer, processor text,
    region text, availability_zone text, availability_zone_id text, instance_type text, market text,
    hourly_micros bigint, reserve_mode text, replaces uuid, holds_cpu_millis bigint,
    holds_memory_bytes bigint, holds_disks smallint, margin_waived boolean, database_pool boolean);

-- name: ResumeReserves :many
update hosts
set phase = 'resuming', phase_message = 'Starting from the reserve', phase_at = now(),
    reserve_mode = null, stopped_at = case when phase = 'stopping' then stopped_at end, updated_at = now()
where id = any(@ids::uuid[]) and (phase = 'stopped' or phase = 'stopping' and stopped_at is not null)
returning id;

-- name: ReturnToReserve :many
update hosts h
set phase = 'preparing', phase_message = 'Preparing to stop into the reserve', phase_at = now(),
    reserve_mode = case when h.id = any(@hibernate_ids::uuid[]) then 'hibernate' else 'stop' end,
    hands_back_at = null, updated_at = now()
where h.id = any(@ids::uuid[]) and h.phase = 'ready' and h.capacity_state = 'available'
  and not exists (
      select 1 from containers c where c.host_id = h.id and c.state <> 'stopped' and not packed(h.provider, h.gpu_count, c.gpu_count)
  )
returning h.id;

-- name: DrainHosts :many
update hosts h
set phase = 'draining', capacity_state = 'draining', capacity_reason = @reason, reserve_mode = null,
    hands_back_at = null, phase_message = 'Draining; no new work is placed here', phase_at = now(), updated_at = now()
where h.id = any(@ids::uuid[]) and h.phase in ('ready', 'preparing')
  and not exists (
      select 1 from containers c where c.host_id = h.id and c.state <> 'stopped' and not packed(h.provider, h.gpu_count, c.gpu_count)
  )
returning h.id;

-- name: SetHandsBack :many
update hosts
set hands_back_at = case when id = any(@back_ids::uuid[]) then coalesce(hands_back_at, now()) end, updated_at = now()
where id = any(@back_ids::uuid[] || @lend_ids::uuid[]) and phase = 'ready' and market = 'on_demand'
returning id;

-- name: RetireReserves :many
update hosts h
set phase = case when h.phase = 'requested' then 'deleted' else 'terminating' end,
    phase_message = case when h.phase = 'requested' then 'Removed' else 'Shutting down' end,
    phase_at = now(), state = 'retired', token_hash = null, updated_at = now()
where h.id = any(@ids::uuid[])
  and (h.phase = 'stopped'
       or (h.phase = 'requested' and (h.launch_lease_until is null or h.launch_lease_until < now())
           and not exists (select 1 from containers c where c.capacity_host_id = h.id and c.state = 'pending')))
returning h.id;

-- name: SetCapacityWaits :execrows
update containers c
set capacity_wait = nullif(w.wait, ''), capacity_host_id = nullif(w.host, '00000000-0000-0000-0000-000000000000'::uuid)
from (select unnest(@ids::uuid[]) as id, unnest(@waits::text[]) as wait, unnest(@hosts::uuid[]) as host) w
where c.id = w.id and c.state = 'pending'
  and (c.capacity_wait is distinct from nullif(w.wait, '')
       or c.capacity_host_id is distinct from nullif(w.host, '00000000-0000-0000-0000-000000000000'::uuid));

-- name: FailPreparing :many
update hosts
set phase = 'terminating', failure = 'service_lost', phase_message = @message, phase_at = now(), state = 'retired',
    token_hash = null, updated_at = now()
where id = any(@ids::uuid[]) and phase = 'preparing' and phase_at < now() - make_interval(secs => @seconds::float8)
  and (updating_until is null or updating_until < now())
returning id;

-- name: UpsertFleetMarkets :exec
insert into fleet_markets (market, plan, generated_at, expires_at)
select v.market, v.plan, v.generated_at, v.expires_at
from jsonb_to_recordset(@markets::jsonb) as v(market text, plan jsonb, generated_at timestamptz, expires_at timestamptz)
on conflict (market) do update
set plan = excluded.plan, generated_at = excluded.generated_at, expires_at = excluded.expires_at;

-- name: HostWaitTrace :one
select coalesce((
    select c.traceparent from containers c
    where c.state = 'pending' and c.capacity_host_id = @host_id and c.traceparent is not null
    order by c.created_at limit 1
), '')::text as traceparent;
