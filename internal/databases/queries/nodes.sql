-- name: ContainerNode :one
select node.id, root.id as root_id, root.workspace_id, root.name, root.engine, root.high_availability,
       root.primary_id::uuid as primary_id, root.sync_state, root.cluster_epoch, root.credentials_version,
       coalesce(pr.role = 'primary' and pr.peer_connected and pr.lag_bytes <= @sync_lag_bytes::bigint, false)::bool as standby_caught_up
from containers c
join databases node on node.workload_id = c.workload_id and node.deleted_at is null
join databases root on root.id = coalesce(node.replica_of, node.id) and root.deleted_at is null
left join database_node_reports pr on pr.database_id = root.primary_id
where c.id = @container_id and c.host_id = @host_id and c.state <> 'stopped';

-- name: NodeReport :one
select container_id, sequence, coalesce(role, '')::text as role, peer_connected, peer_sync,
       (streamed_from is not null)::bool as streamed
from database_node_reports where database_id = @database_id;

-- name: StoreNodeReport :exec
insert into database_node_reports as r (database_id, container_id, sequence, role, peer_connected, peer_sync, lag_bytes, streamed_from,
                                        credentials_applied, credentials_failed, volume_used_bytes, volume_total_bytes, memory_used_bytes)
values (@database_id, @container_id, @sequence, sqlc.narg(role), @peer_connected, @peer_sync, @lag_bytes, sqlc.narg(streamed_from),
        @credentials_applied, @credentials_failed::text[], @volume_used_bytes, @volume_total_bytes, sqlc.narg(memory_used_bytes))
on conflict (database_id) do update
set container_id = excluded.container_id, sequence = excluded.sequence, role = excluded.role,
    peer_connected = excluded.peer_connected, peer_sync = excluded.peer_sync, lag_bytes = excluded.lag_bytes,
    credentials_applied = excluded.credentials_applied, credentials_failed = excluded.credentials_failed,
    volume_used_bytes = excluded.volume_used_bytes, volume_total_bytes = excluded.volume_total_bytes,
    memory_used_bytes = coalesce(excluded.memory_used_bytes, r.memory_used_bytes),
    streamed_from = case when r.container_id = excluded.container_id and not @rebuilds::bool
                         then coalesce(excluded.streamed_from, r.streamed_from)
                         else excluded.streamed_from end,
    reported_at = now();

-- name: ForgetStreaming :exec
update database_node_reports r set streamed_from = null
from databases n
where n.id = r.database_id and coalesce(n.replica_of, n.id) = @id::uuid;

-- name: DeleteNodeReports :exec
delete from database_node_reports r
using databases n
where n.id = r.database_id and coalesce(n.replica_of, n.id) = @id::uuid;

-- name: ClusterNodes :many
select f.id, f.name, f.workload_id, w.name as workload_name, f.block_volume_id, (f.id = root.primary_id)::bool as is_primary,
       f.desired_state, f.size, f.volume_state, f.volume_target_gib, f.region, f.zone,
       (f.replica_of is not null)::bool as replica,
       (n.place_region is not null)::bool as placed,
       exists (select 1 from pod_addresses a
               where a.workspace_id = root.workspace_id and a.alias = @read_alias::text
                 and a.workload_id = f.workload_id)::bool as reads_here,
       exists (select 1 from containers c
               where c.workload_id = f.workload_id and c.state in ('starting', 'ready', 'draining'))::bool as running,
       (serving.id is not null)::bool as serving,
       coalesce(serving.state = 'ready', false)::bool as ready,
       (serving.id is not null and serving.release_id = w.active_release_id)::bool as current,
       serving.release_id as serving_release_id,
       (select r.memory_used_bytes from database_node_reports r where r.database_id = f.id) as memory_used_bytes,
       -- A container is ready while it copies or converts, so execution
       -- counts no failed start for one that ends after that.
       (f.start_failures >= @start_failure_limit::int or (
           select count(*) from containers c
           where c.workload_id = f.workload_id and c.created_at >= root.upgrade_step_at
             and c.stop_reason in ('start_failed', 'crashed', 'out_of_memory', 'exited')) >= @start_failure_limit::int)::bool as gave_up,
       exists (select 1 from block_volumes v
               where v.id = f.block_volume_id and v.epoch > root.upgrade_volume_epoch)::bool as disk_taken,
       exists (select 1 from containers c
               where c.workload_id = f.workload_id and c.created_at >= root.upgrade_step_at
                 and c.exit_code = @unconverted_exit::int)::bool as unconverted,
       coalesce(h.market = 'spot', false)::bool as on_spot,
       exists (select 1 from hosts s
               where s.id = serving.spot_host_id and s.market = 'spot' and s.state = 'online' and s.phase = 'ready')::bool as spot_ready,
       coalesce(h.state = 'online' and h.last_seen_at < now() - make_interval(secs => @silent_seconds::float8)
                and host_silence_counts_at(@heartbeat_seconds::float8, @serving_seconds::float8) < now(), false)::bool as host_silent,
       coalesce(greatest(extract(epoch from greatest(h.last_seen_at + make_interval(secs => @silent_seconds::float8),
                                                     host_silence_counts_at(@heartbeat_seconds::float8, @serving_seconds::float8)) - now()), 0),
                0)::float8 as silent_in_seconds,
       coalesce(rep.role, '')::text as reported_role,
       coalesce(rep.peer_connected, false)::bool as peer_connected,
       coalesce(rep.lag_bytes, 0)::bigint as lag_bytes,
       coalesce(rep.streamed_from = root.primary_id, false)::bool as streamed
from databases root
join database_facts f on coalesce(f.replica_of, f.id) = root.id
join databases n on n.id = f.id
join workloads w on w.id = f.workload_id
left join lateral (
    select c.id, c.host_id, c.release_id, c.spot_host_id, c.state from containers c
    where c.workload_id = f.workload_id and c.state in ('starting', 'ready')
    order by c.id desc limit 1
) serving on true
left join hosts h on h.id = serving.host_id
left join database_node_reports rep on rep.database_id = f.id and rep.container_id = serving.id
where root.id = @id and root.replica_of is null and root.deleted_at is null
order by f.replica_of nulls first, f.id;

-- name: Clusters :many
select d.id, d.workspace_id, d.name, d.workload_id, d.block_volume_id, d.engine, d.major_version, d.mode,
       d.high_availability, d.primary_id::uuid as primary_id, d.sync_state, d.cluster_epoch, d.resize_to, d.upgrade_from, d.upgrade_to, d.upgrade_step, d.upgrade_backup_id, d.upgrade_failure
from databases d
where d.replica_of is null and d.deleted_at is null and d.id > @after
  and (d.high_availability or d.resize_to is not null or d.upgrade_to is not null)
order by d.id
limit @max_rows;

-- name: InsertReplica :one
insert into databases (workspace_id, name, workload_id, block_volume_id, engine, major_version, mode, replica_of, engine_uid)
select root.workspace_id, @name, @workload_id, sqlc.narg(block_volume_id), root.engine, root.major_version, root.mode, root.id, null
from databases root
where root.id = @replica_of and root.replica_of is null and root.deleted_at is null
returning id;

-- name: SetHighAvailability :exec
update databases set high_availability = @high_availability where id = @id and replica_of is null;

-- name: PlaceNode :exec
update databases set place_region = @region::text, avoid_zone = @avoid_zone::text
where id = @id and replica_of is not null;

-- name: SetResize :exec
update databases set resize_to = sqlc.narg(resize_to) where id = @id and replica_of is null;

-- name: ReleaseDeletedNodeVolume :exec
update databases set block_volume_id = null where id = @id and deleted_at is not null;

-- name: ExchangeWorkloads :exec
update databases d
set workload_id = o.workload_id
from databases o
where (d.id = @root and o.id = @replica) or (d.id = @replica and o.id = @root);

-- name: SetNodeVolume :exec
update databases set block_volume_id = sqlc.narg(block_volume_id) where id = @id;

-- name: StartUpgrade :exec
update databases
set upgrade_from = major_version, upgrade_to = @upgrade_to::int, upgrade_step = @step::text, upgrade_step_at = now(), upgrade_failure = ''
where id = @id and replica_of is null and upgrade_to is null;

-- name: SetUpgradeStep :exec
update databases
set upgrade_step = @step::text, upgrade_step_at = now(), upgrade_backup_id = sqlc.narg(backup_id)
where id = @id and upgrade_to is not null;

-- name: ConvertUpgrade :exec
update databases d
set major_version = root.upgrade_to,
    upgrade_step = case when d.id = root.id then @step::text end,
    upgrade_step_at = case when d.id = root.id then now() end,
    upgrade_volume_epoch = case when d.id = root.id then v.epoch end,
    cluster_epoch = d.cluster_epoch + case when d.id = root.id then 1 else 0 end
from databases root
join databases p on p.id = root.primary_id
left join block_volumes v on v.id = p.block_volume_id
where root.id = @id and root.upgrade_to is not null and coalesce(d.replica_of, d.id) = root.id and d.deleted_at is null;

-- name: FailUpgrade :exec
update databases set upgrade_step = @step::text, upgrade_failure = @failure::text where id = @id and upgrade_to is not null;

-- name: RetryUpgrade :exec
update databases
set upgrade_step = @step::text, upgrade_step_at = now(), upgrade_failure = '', cluster_epoch = cluster_epoch + 1
where id = @id and upgrade_to is not null;

-- name: EndUpgrade :exec
update databases d
set major_version = @major_version, upgrade_from = null, upgrade_to = null, upgrade_step = null, upgrade_step_at = null,
    upgrade_volume_epoch = null, upgrade_backup_id = null, upgrade_failure = case when d.replica_of is null then @failure::text else '' end
where coalesce(d.replica_of, d.id) = @id::uuid and d.deleted_at is null;
