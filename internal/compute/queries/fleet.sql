-- name: MoveLaunchPool :execrows
update hosts
set instance_type = @instance_type, region = @region, availability_zone = @availability_zone,
    availability_zone_id = @availability_zone_id, hourly_micros = @hourly_micros,
    cpu_millis = @cpu_millis, memory_bytes = @memory_bytes, processor = nullif(@processor::text, ''), launch_pools = launch_pools + 1, launch_attempts = 0,
    launch_lease_until = now() + make_interval(secs => @lease_seconds::float8),
    updated_at = now()
where id = @id and action_token = @token and phase = 'requested';

-- name: HostWaiters :many
select coalesce(r.spec -> 'placement' ->> 'region', '')::text as region,
       coalesce(dp.region, '')::text as database_region,
       coalesce(dp.zone, r.spec -> 'placement' ->> 'availability_zone', '')::text as zone,
       coalesce(dp.avoid_zone, '')::text as avoid_zone,
       coalesce(dp.spot, (r.spec -> 'placement' ->> 'preemptible')::boolean, true)::bool as preemptible,
       coalesce(jsonb_array_length(r.spec -> 'disks'), 0)::int as disks,
       coalesce(ms.processor, '')::text as processor,
       sb.region as read_region, coalesce(vb.bytes, 0)::bigint as read_bytes
from containers c
left join releases r on r.id = c.release_id
left join memory_snapshots ms on ms.id = c.snapshot_id
cross join lateral (select volume_read_bytes(c.workspace_id, r.spec -> 'volumes') as bytes) vb
left join workspace_buckets sb on sb.workspace_id = c.workspace_id and vb.bytes is not null
left join databases d on d.workload_id = c.workload_id
left join database_places dp on dp.database_id = d.id
where c.state = 'pending' and c.capacity_host_id = @host_id;

-- name: RecordLaunch :execrows
update hosts
set instance_id = @instance_id, availability_zone = @availability_zone, availability_zone_id = @availability_zone_id,
    phase = 'provisioning', phase_message = 'Instance is starting; waiting for the node to report', phase_at = now(),
    launched_at = now(), launch_lease_until = null, updated_at = now(),
    authorization_id = sqlc.narg(authorization_id), node_role_arn = @node_role_arn,
    spot_request_id = sqlc.narg(spot_request_id), node_image = @node_image,
    hibernation_configured = @hibernation_configured
where id = @id and action_token = @token and phase = 'requested';

-- name: RequeueLaunch :exec
update hosts
set launch_lease_until = now(), launch_attempts = launch_attempts - 1, updated_at = now()
where id = @id and action_token = @token and phase = 'requested';

-- name: FailLaunch :execrows
update hosts
set phase = 'failed', failure = @failure, phase_message = @message, phase_at = now(), state = 'retired',
    token_hash = null, launch_lease_until = null, updated_at = now()
where id = @id and action_token = @token and phase = 'requested';

-- name: FailHost :execrows
update hosts
set phase = 'failed', failure = @failure, phase_message = @message, phase_at = now(), state = 'retired',
    token_hash = null, launch_lease_until = null, updated_at = now()
where id = @id and phase = @from_phase;

-- name: EndHost :execrows
update hosts
set phase = 'terminating', failure = @failure, phase_message = @message, phase_at = now(), state = 'retired',
    token_hash = null, updated_at = now()
where id = @id and phase = @from_phase;

-- name: EndLostHost :execrows
update hosts
set phase = 'terminating', failure = 'service_lost', phase_message = @message, phase_at = now(), state = 'retired',
    token_hash = null, updated_at = now()
where id = @id and phase = 'ready' and state = 'lost'
  and last_seen_at < now() - make_interval(secs => @silent_seconds::float8)
  and (updating_until is null or updating_until < now());

-- name: RefuseRightsize :exec
update hosts set rightsize_refused_at = now(), updated_at = now() where id = @id;

-- name: InsertCooldown :exec
insert into capacity_cooldowns (connection_key, region, availability_zone_id, instance_type, market, until, cooled_for, reason, walk)
values (@connection_key, @region, @availability_zone_id, @instance_type, @market, now() + make_interval(secs => @seconds::float8),
        make_interval(secs => @seconds::float8), @reason, sqlc.narg('walk'))
on conflict (connection_key, region, availability_zone_id, instance_type, market)
do update set
    cooled_for = case when capacity_cooldowns.until > now() then capacity_cooldowns.cooled_for
                      else least(greatest(capacity_cooldowns.cooled_for * 2, excluded.cooled_for), make_interval(secs => @max_seconds::float8)) end,
    until = case when capacity_cooldowns.until > now() then capacity_cooldowns.until
                 else now() + least(greatest(capacity_cooldowns.cooled_for * 2, excluded.cooled_for), make_interval(secs => @max_seconds::float8)) end,
    reason = excluded.reason,
    walk = case when capacity_cooldowns.until > now() then coalesce(capacity_cooldowns.walk, excluded.walk) else excluded.walk end;

-- name: AlignWalk :exec
with walked as (
    select connection_key, region, availability_zone_id, instance_type, market, until
    from capacity_cooldowns
    where capacity_cooldowns.walk = @walk::uuid
    order by connection_key, region, availability_zone_id, instance_type, market
    for update
)
update capacity_cooldowns cd set until = (select max(until) from walked)
from walked w
where (cd.connection_key, cd.region, cd.availability_zone_id, cd.instance_type, cd.market)
    = (w.connection_key, w.region, w.availability_zone_id, w.instance_type, w.market);

-- name: ClearCooldown :exec
delete from capacity_cooldowns
where connection_key = @connection_key and region = @region and availability_zone_id in (@availability_zone_id, '')
  and instance_type = @instance_type and market = @market;

-- name: DrainConnectionHosts :many
with ended as (
    update hosts h
    set phase = 'terminating', phase_message = 'Shutting down', phase_at = now(), state = 'retired', token_hash = null,
        updated_at = now()
    from cloud_connections cc
    where cc.id = h.connection_id and cc.phase = 'disconnect_draining' and h.phase in ('preparing', 'stopping', 'stopped', 'resuming')
    returning h.id
), drained as (
    update hosts h
    set phase = 'draining', capacity_state = 'draining', capacity_reason = 'disconnecting',
        phase_message = 'Draining; no new work is placed here', phase_at = now(), updated_at = now()
    from cloud_connections cc
    where cc.id = h.connection_id and cc.phase = 'disconnect_draining' and h.phase in ('ready', 'joining')
    returning h.id
)
select id from ended union all select id from drained;

-- name: CancelConnectionLaunches :exec
update hosts h
set phase = 'deleted', phase_message = 'Removed', phase_at = now(), state = 'retired', token_hash = null, updated_at = now()
from cloud_connections cc
where cc.id = h.connection_id and cc.phase = 'disconnect_draining' and h.phase = 'requested'
  and (h.launch_lease_until is null or h.launch_lease_until < now());

-- name: FleetHostsInRegion :many
select id, phase, phase_message, state, instance_id, launched_at, last_seen_at, phase_at, updating_until, stop_requested_at,
       interruption_at, failure, database_pool, region, connection_id
from hosts
where provider = 'aws' and region = @region
  and connection_id is not distinct from sqlc.narg(connection_id)::uuid
  and phase not in ('deleted', 'failed', 'requested')
order by id;

-- name: FleetRegions :many
select distinct h.connection_id, h.region from hosts h
where h.provider = 'aws' and h.region <> ''
  and (h.phase not in ('deleted', 'failed', 'requested')
       or (h.instance_id is not null and h.instance_terminated_at is null
           and exists (select 1 from block_volumes v where v.attach_host_id = h.id)));

-- name: LiveHosts :many
select id, instance_id, spot_request_id from hosts where id = any(@ids::uuid[]) and phase not in ('deleted', 'failed');

-- name: SetHostPhase :execrows
update hosts
set phase = @phase, phase_message = @message, phase_at = now(), updated_at = now()
where id = @id and phase = @from_phase;

-- name: MarkHostDeleted :execrows
update hosts
set phase = 'deleted', phase_message = 'Removed', phase_at = now(), state = 'retired', token_hash = null, updated_at = now()
where id = @id and phase = @from_phase;

-- name: UnconfirmedInstances :many
select h.id, h.instance_id::text as instance_id,
       coalesce(h.launched_at < now() - make_interval(secs => @launch_grace_seconds::float8), false)::bool as listed
from hosts h
where h.provider = 'aws' and h.region = @region
  and h.connection_id is not distinct from sqlc.narg(connection_id)::uuid
  and h.phase in ('deleted', 'failed') and h.instance_id is not null and h.instance_terminated_at is null
  and exists (select 1 from block_volumes v where v.attach_host_id = h.id)
order by h.id;

-- name: UnconfirmedRegions :many
select distinct h.connection_id, h.region
from block_volumes v
join hosts h on h.id = v.attach_host_id
where h.provider = 'aws' and h.region <> ''
  and h.phase in ('deleted', 'failed') and h.instance_id is not null and h.instance_terminated_at is null;

-- name: InstancesAwaited :one
select exists (
    select 1 from block_volumes v
    join hosts h on h.id = v.attach_host_id
    where h.provider = 'aws' and h.region <> ''
      and h.phase in ('terminating', 'deleted', 'failed') and h.instance_id is not null and h.instance_terminated_at is null
)::boolean;

-- name: WatchedHosts :many
select h.id, h.phase, h.phase_message, h.state, h.instance_id, h.launched_at, h.last_seen_at, h.phase_at, h.updating_until,
       h.stop_requested_at, h.interruption_at, h.failure, h.database_pool, h.region, h.connection_id
from hosts h
where h.provider = 'aws' and h.region <> '' and h.instance_id is not null
  and ((h.state in ('online', 'lost') and h.phase not in ('deleted', 'failed', 'requested', 'terminating')
        and h.last_seen_at < now() - make_interval(secs => @silent_seconds::float8)
        and not (h.phase = 'resuming' or h.phase in ('stopping', 'stopped') and h.reserve_mode is not null))
       or (h.phase = 'terminating' and exists (select 1 from block_volumes v where v.attach_host_id = h.id)))
order by (h.phase = 'terminating') desc, h.last_seen_at, h.id
limit @batch_size;

-- name: MarkInstancesTerminated :many
update hosts set instance_terminated_at = now(), updated_at = now()
where id = any(@ids::uuid[]) and instance_terminated_at is null
returning id;

-- name: HostInstanceTerminated :one
select (instance_terminated_at is not null)::boolean as terminated from hosts where id = @id;

-- name: ConnectionAccounts :many
select cc.id, cc.phase, a.id as authorization_id, a.phase as authorization_phase, a.role_arn, a.external_id,
       a.node_instance_profile, a.node_role_arn, a.capabilities,
       exists (select 1 from cloud_authorizations r where r.connection_id = cc.id and r.slot = 'retiring')::boolean
           as retiring,
       exists (select 1 from workspaces w where w.connection_id = cc.id and w.state = 'active')::boolean as in_use
from cloud_connections cc
join cloud_authorizations a on a.connection_id = cc.id and a.slot = 'active'
where sqlc.narg(connection_id)::uuid is null or cc.id = sqlc.narg(connection_id)::uuid
order by cc.id;

-- name: ShareConnections :exec
-- No connection leaves hosting while a planning pass writes hosts into it.
select id from cloud_connections for share;

-- name: PlatformInUse :one
select exists (select 1 from workspaces where connection_id is null and state = 'active')::boolean as in_use,
       fleet_stopped()::boolean as stopped;


-- name: FleetNetworks :many
select owner, region, network from fleet_networks
where network is not null and (sqlc.narg(owner)::text is null or owner = sqlc.narg(owner)::text)
order by owner, region;

-- name: CheckedNetworks :many
select owner, region from fleet_networks
where checked_at > now() - make_interval(secs => case when error is null then @ensured_seconds::float8 else @failed_seconds::float8 end);

-- name: TryNetworksLock :one
-- One session at a time makes or deletes fleet networks.
select pg_try_advisory_lock(hashtextextended('fleet-networks', 0))::bool;

-- name: ReleaseNetworksLock :exec
select pg_advisory_unlock(hashtextextended('fleet-networks', 0));

-- name: UpsertFleetNetwork :exec
insert into fleet_networks (owner, region, network, checked_at)
values (@owner, @region, @network, now())
on conflict (owner, region) do update set network = excluded.network, checked_at = excluded.checked_at, error = null;

-- name: FailFleetNetwork :exec
insert into fleet_networks (owner, region, checked_at, error)
values (@owner, @region, now(), @error)
on conflict (owner, region) do update set checked_at = excluded.checked_at, error = excluded.error;


-- name: PurgeHostPhaseChanges :execrows
delete from host_phase_changes c
where c.at < now() - make_interval(secs => @seconds::float8)
  and exists (select 1 from host_phase_changes n
              where n.host_id = c.host_id and n.at > c.at and n.at < now() - make_interval(secs => @seconds::float8));

-- name: AtLossSpentToday :one
with changes as (
    select h.id, h.hourly_micros, c.phase, c.at,
           lead(c.at, 1, now()) over (partition by c.host_id order by c.at) as until
    from hosts h
    join host_phase_changes c on c.host_id = h.id
    where h.provider = 'aws' and h.margin_waived and h.connection_id is null and h.hourly_micros is not null
      and c.host_id in (select x.host_id from host_phase_changes x join hosts w on w.id = x.host_id
                        where w.provider = 'aws' and w.margin_waived and x.at >= date_trunc('day', now() at time zone 'utc') at time zone 'utc'
                        union select id from hosts where provider = 'aws' and margin_waived and phase not in ('deleted', 'failed'))
)
select coalesce(sum(hourly_micros * extract(epoch from
           least(until, now()) - greatest(at, date_trunc('day', now() at time zone 'utc') at time zone 'utc')) / 3600), 0)::bigint
from changes
where phase = any(@billed_phases::text[])
  and until > date_trunc('day', now() at time zone 'utc') at time zone 'utc';
