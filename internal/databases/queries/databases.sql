-- name: WorkspaceConnection :one
select connection_id from workspaces where id = @id;

-- name: LiveDatabaseNamed :one
select id from databases where workspace_id = @workspace_id and name = @name and deleted_at is null and replica_of is null;

-- name: InsertDatabase :one
insert into databases (id, workspace_id, name, workload_id, block_volume_id, engine, major_version, mode, restored_from,
                       primary_id, sync_state)
select fresh.id, @workspace_id, @name, @workload_id, sqlc.narg(block_volume_id), @engine, @major_version, @mode,
       sqlc.narg(restored_from), fresh.id, sqlc.narg(sync_state)
from (select uuidv7() as id) fresh
returning id;

-- name: LockDatabase :one
select d.id, d.workspace_id, d.name, d.workload_id, d.block_volume_id, d.engine, d.major_version, d.mode,
       d.high_availability, d.primary_id::uuid as primary_id, d.sync_state, d.cluster_epoch, d.resize_to, d.upgrade_from, d.upgrade_to, d.upgrade_step, d.upgrade_backup_id, d.upgrade_failure
from databases d
where d.workspace_id = @workspace_id and d.id = @id and d.deleted_at is null and d.replica_of is null
for update;

-- name: LockWorkspaceDatabases :many
select d.id, d.workspace_id, d.name, d.workload_id, d.block_volume_id, d.engine, d.major_version, d.mode,
       d.high_availability, d.primary_id::uuid as primary_id, d.sync_state, d.cluster_epoch, d.resize_to, d.upgrade_from, d.upgrade_to, d.upgrade_step, d.upgrade_backup_id, d.upgrade_failure
from databases d
join workspaces w on w.id = d.workspace_id
where d.workspace_id = @workspace_id and d.deleted_at is null and d.replica_of is null
  and (not @platform_only::bool or w.connection_id is null)
order by d.id
for update of d;

-- name: MarkDatabaseDeleted :exec
update databases set deleted_at = now() where id = @id;

-- name: DatabaseFacts :one
select sqlc.embed(f), sqlc.embed(p), d.resize_to, d.upgrade_failure, pub.public_id, ro.public_id as public_read_id,
       d.volume_auto_grow_limit_gib,
       coalesce((select max(rep.volume_used_bytes) from database_facts n
                 join database_node_reports rep on rep.database_id = n.id and rep.container_id = n.container_id
                 where coalesce(n.replica_of, n.id) = f.id), 0)::bigint as volume_used_bytes
from database_facts f
join databases d on d.id = f.id
join database_facts p on p.id = f.primary_id
left join pod_addresses pub on pub.workspace_id = f.workspace_id and pub.alias = f.name
left join pod_addresses ro on ro.workspace_id = f.workspace_id and ro.alias = f.name || @read_alias_suffix::text
where f.workspace_id = @workspace_id and f.id = @id and f.replica_of is null;

-- name: DatabaseNodeFacts :many
select sqlc.embed(f), root.id as root_id, (f.id = root.primary_id)::bool as is_primary,
       coalesce(rep.role, '')::text as reported_role,
       coalesce(rep.peer_connected, false)::bool as peer_connected,
       coalesce(rep.lag_bytes, 0)::bigint as lag_bytes
from databases root
join database_facts f on coalesce(f.replica_of, f.id) = root.id
left join database_node_reports rep on rep.database_id = f.id and rep.container_id = f.container_id
where root.workspace_id = @workspace_id and root.id = any(@ids::uuid[]) and root.replica_of is null and root.deleted_at is null
order by root.id, is_primary desc, f.id;

-- name: DatabasePrimary :one
select n.id, n.name, n.workload_id, n.block_volume_id
from databases d
join databases n on n.id = d.primary_id and n.deleted_at is null
where d.id = @id and d.replica_of is null and d.deleted_at is null;

-- name: SetPrimary :one
update databases d
set primary_id = n.id, sync_state = case when d.sync_state is not null then 'solo' end, cluster_epoch = d.cluster_epoch + 1
from databases n
where d.id = @id and d.replica_of is null and d.deleted_at is null and d.primary_id = @from_primary_id::uuid
  and d.cluster_epoch = @epoch and n.id = @primary_id::uuid and n.id <> d.primary_id and coalesce(n.replica_of, n.id) = d.id and n.deleted_at is null
returning d.cluster_epoch;

-- name: SetSyncState :one
update databases d
set sync_state = @sync_state::text, cluster_epoch = d.cluster_epoch + 1
where d.id = @id and d.replica_of is null and d.deleted_at is null and d.primary_id = @primary_id::uuid
  and d.cluster_epoch = @epoch and d.sync_state is not null and d.sync_state <> @sync_state::text
returning d.cluster_epoch;

-- name: DatabaseRelease :one
select w.active_release_id::uuid
from databases d
join databases p on p.id = d.primary_id
join workloads w on w.id = p.workload_id
where d.workspace_id = @workspace_id and d.id = @id and d.deleted_at is null and d.replica_of is null
  and w.active_release_id is not null;

-- name: WorkspaceDatabaseFacts :many
select sqlc.embed(f), sqlc.embed(p), d.resize_to, d.upgrade_failure, pub.public_id, ro.public_id as public_read_id,
       d.volume_auto_grow_limit_gib,
       coalesce((select max(rep.volume_used_bytes) from database_facts n
                 join database_node_reports rep on rep.database_id = n.id and rep.container_id = n.container_id
                 where coalesce(n.replica_of, n.id) = f.id), 0)::bigint as volume_used_bytes
from database_facts f
join databases d on d.id = f.id
join database_facts p on p.id = f.primary_id
left join pod_addresses pub on pub.workspace_id = f.workspace_id and pub.alias = f.name
left join pod_addresses ro on ro.workspace_id = f.workspace_id and ro.alias = f.name || @read_alias_suffix::text
where f.workspace_id = @workspace_id and f.name > @after_name and f.replica_of is null
  and (sqlc.narg(name)::text is null or f.name = sqlc.narg(name)::text)
order by f.name
limit @max_rows;

-- name: AllDatabaseFacts :many
select f.* from database_facts f
where f.id > @after
order by f.id
limit @max_rows;

-- name: AnnounceStatus :execrows
update databases set announced_phase = @phase, announced_reason = @reason
where id = @id and deleted_at is null and (announced_phase <> @phase or announced_reason <> @reason);

-- name: BackupInProgress :one
select exists (
    select 1 from block_volume_snapshots s
    where s.database_id = @database_id and s.kind <> 'final' and s.state = 'creating'
)::bool;

-- name: DatabasesDueForBackup :many
select root.id, root.workspace_id
from databases root
join database_facts f on f.id = root.primary_id
join block_volumes v on v.id = f.block_volume_id
where root.replica_of is null and root.deleted_at is null and root.upgrade_to is null and f.container_state = 'ready'
  and v.ec2_volume_id is not null and v.formatted_at is not null and v.delete_requested_at is null
  and v.state not in ('creating', 'deleting', 'lost')
  and root.id > @after and (sqlc.narg(only_id)::uuid is null or root.id = sqlc.narg(only_id)::uuid)
  and not exists (
      select 1 from block_volume_snapshots s
      where s.database_id = root.id and s.kind <> 'final'
        and (s.state = 'creating'
             or (s.state = 'ready' and s.taken_at > now() - make_interval(secs => @every_seconds::float8))
             or (s.state = 'failed' and s.taken_at > now() - make_interval(secs => @retry_seconds::float8))))
order by root.id
limit @max_rows;

-- name: DatabasesWithSupersededBackups :many
select root.id, root.workspace_id
from databases root
join database_facts f on f.id = root.primary_id
join block_volumes v on v.id = f.block_volume_id
where root.id > @after and root.replica_of is null and root.deleted_at is null
  and v.state <> 'lost' and v.failure_code is null and f.start_failures < @start_failure_limit::integer
  and exists (
      select 1 from block_volume_snapshots s
      join block_volume_snapshots newer on newer.database_id = s.database_id and newer.id > s.id
      where s.database_id = root.id and s.kind <> 'final' and s.state in ('ready', 'failed') and s.expires_at is null
        and newer.kind <> 'final' and newer.state = 'ready')
order by root.id
limit @max_rows;

-- name: VolumeAutoGrowLimit :one
select volume_auto_grow_limit_gib from databases where id = @id;

-- name: SetVolumeAutoGrowLimit :exec
update databases set volume_auto_grow_limit_gib = sqlc.narg(limit_gib) where id = @id;

-- name: MarkVolumeGrown :exec
update databases set volume_grown_at = now() where id = @id;

-- name: DatabasesWithFullVolumes :many
-- A volume grows a step only once every node's volume holds the last one.
select d.id, d.workspace_id, volumes.target_gib, d.volume_auto_grow_limit_gib::integer as limit_gib
from databases d
cross join lateral (
    select coalesce(max(v.target_gib), 0)::integer as target_gib,
           coalesce(bool_and(v.size_gib = v.target_gib and v.failure_code is null and v.state <> 'lost'), false)::boolean as settled
    from databases n
    join block_volumes v on v.id = n.block_volume_id
    where coalesce(n.replica_of, n.id) = d.id and n.deleted_at is null) volumes
where d.replica_of is null and d.deleted_at is null and d.upgrade_to is null and d.id > @after
  and (sqlc.narg(database_id)::uuid is null or d.id = sqlc.narg(database_id)::uuid)
  and volumes.settled and volumes.target_gib < d.volume_auto_grow_limit_gib
  and (d.volume_grown_at is null or d.volume_grown_at <= now() - make_interval(secs => @wait_seconds::float8))
  and exists (
      select from databases n
      join containers c on c.workload_id = n.workload_id and c.state = 'ready'
      join database_node_reports rep on rep.database_id = n.id and rep.container_id = c.id
      where coalesce(n.replica_of, n.id) = d.id and n.deleted_at is null
        and rep.reported_at > now() - make_interval(secs => @fresh_seconds::float8)
        and rep.volume_total_bytes > 0
        and rep.volume_used_bytes::numeric * 100 >= rep.volume_total_bytes::numeric * @at_percent::int)
order by d.id
limit @max_rows;
