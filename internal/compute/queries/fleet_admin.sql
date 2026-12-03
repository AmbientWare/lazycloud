-- name: PlatformHosts :many
select h.id, h.provider, h.phase, h.state, h.capacity_state, h.last_seen_at,
       (h.token_hash is not null)::bool as enrolled, h.instance_id::text as instance_id, h.region, h.instance_type,
       h.market, h.gpu_type, h.gpu_count, h.cpu_millis, h.memory_bytes, h.agent_version, h.reserve_mode,
       h.image_evidence, on_target(h.rollout_bucket, h.agent_version)::bool as agent_current,
       on_target(h.rollout_bucket, h.prepared_agent_version)::bool as prepared_current,
       coalesce(used.cpu, 0)::bigint as used_cpu, coalesce(used.memory, 0)::bigint as used_memory,
       coalesce(used.gpus, 0)::int as used_gpus, coalesce(used.containers, 0)::int as containers
from hosts h
left join lateral (
    select sum(c.cpu_millis) as cpu, sum(c.memory_bytes) as memory,
           sum(c.gpu_count) as gpus, count(*) as containers
    from containers c
    where c.host_id = h.id and c.state <> 'stopped'
) used on true
where h.kind = 'platform' and h.instance_id is not null and h.phase not in ('deleted', 'failed')
  and h.id > @after_id
order by h.id
limit @max_rows;

-- name: FleetRollout :many
select h.phase, h.capacity_state, h.image_evidence, h.reserve_mode,
       (h.state = 'online' and coalesce(h.last_seen_at > @live_after::timestamptz, false))::bool as connected,
       (h.token_hash is not null)::bool as enrolled,
       on_target(h.rollout_bucket, h.agent_version)::bool as agent_current,
       count(*)::int as hosts
from hosts h
where h.kind = 'platform' and h.phase not in ('deleted', 'failed')
group by 1, 2, 3, 4, 5, 6, 7;

-- name: PlatformHostSpend :many
with platform as (
    select id from hosts
    where kind = 'platform' and provider = 'aws' and (phase not in ('deleted', 'failed') or phase_at > @since::timestamptz)
), changes as (
    select c.host_id, c.at, c.phase
    from platform p join host_phase_changes c on c.host_id = p.id and c.at >= @since::timestamptz
    union all
    select p.id, b.at, b.phase
    from platform p
    cross join lateral (select at, phase from host_phase_changes
                        where host_id = p.id and at < @since::timestamptz order by at desc limit 1) b
), spans as (
    select host_id, phase, greatest(at, @since::timestamptz) as began,
           lead(at, 1, now()) over (partition by host_id order by at) as until
    from changes
)
select h.id, h.instance_type, h.region, h.hibernation_configured, h.phase,
       coalesce(h.hourly_micros, 0)::bigint as hourly_micros,
       coalesce(sum(extract(epoch from s.until - s.began)) filter (where s.phase = any(@billed_phases::text[])), 0)::float8 as running_seconds,
       coalesce(sum(extract(epoch from s.until - s.began)) filter (where s.phase = 'stopped'), 0)::float8 as stopped_seconds
from hosts h
join spans s on s.host_id = h.id
group by h.id
order by h.id;
