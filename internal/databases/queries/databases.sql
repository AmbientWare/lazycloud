-- name: WorkspaceConnection :one
select connection_id from workspaces where id = @id;

-- name: LiveDatabaseNamed :one
select id from databases where workspace_id = @workspace_id and name = @name and deleted_at is null;

-- name: InsertDatabase :one
insert into databases (workspace_id, name, workload_id, block_volume_id, engine, major_version, mode, restored_from)
values (@workspace_id, @name, @workload_id, sqlc.narg(block_volume_id), @engine, @major_version, @mode, sqlc.narg(restored_from))
returning id;

-- name: LockDatabase :one
select d.id, d.workspace_id, d.name, d.workload_id, d.block_volume_id, d.engine, d.major_version, d.mode
from databases d
where d.workspace_id = @workspace_id and d.id = @id and d.deleted_at is null
for update;

-- name: LockWorkspaceDatabases :many
select d.id, d.workspace_id, d.name, d.workload_id, d.block_volume_id, d.engine, d.major_version, d.mode
from databases d
join workspaces w on w.id = d.workspace_id
where d.workspace_id = @workspace_id and d.deleted_at is null
  and (not @platform_only::bool or w.connection_id is null)
order by d.id
for update of d;

-- name: MarkDatabaseDeleted :exec
update databases set deleted_at = now() where id = @id;

-- name: DatabaseFacts :one
select f.* from database_facts f where f.workspace_id = @workspace_id and f.id = @id;

-- name: DatabaseRelease :one
select w.active_release_id::uuid from databases d join workloads w on w.id = d.workload_id
where d.workspace_id = @workspace_id and d.id = @id and d.deleted_at is null and w.active_release_id is not null;

-- name: WorkspaceDatabaseFacts :many
select f.* from database_facts f
where f.workspace_id = @workspace_id and f.name > @after_name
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
    where s.block_volume_id = @block_volume_id and s.kind <> 'final' and s.state = 'creating'
)::bool;

-- name: DatabasesDueForBackup :many
select f.id, f.workspace_id
from database_facts f
join block_volumes v on v.id = f.block_volume_id
where f.container_state = 'ready'
  and v.ec2_volume_id is not null and v.formatted_at is not null and v.delete_requested_at is null
  and v.state not in ('creating', 'deleting', 'lost')
  and f.id > @after and (sqlc.narg(only_id)::uuid is null or f.id = sqlc.narg(only_id)::uuid)
  and not exists (
      select 1 from block_volume_snapshots s
      where s.block_volume_id = v.id and s.kind <> 'final'
        and (s.state = 'creating'
             or (s.state = 'ready' and s.taken_at > now() - make_interval(secs => @every_seconds::float8))
             or (s.state = 'failed' and s.taken_at > now() - make_interval(secs => @retry_seconds::float8))))
order by f.id
limit @max_rows;

-- name: VolumesWithSupersededBackups :many
select v.id
from database_facts f
join block_volumes v on v.id = f.block_volume_id
where v.state <> 'lost' and v.failure_code is null and f.start_failures < @start_failure_limit::integer
  and exists (
      select 1 from block_volume_snapshots s
      join block_volume_snapshots newer on newer.block_volume_id = s.block_volume_id and newer.id > s.id
      where s.block_volume_id = v.id and s.kind <> 'final' and s.state in ('ready', 'failed') and s.expires_at is null
        and newer.kind <> 'final' and newer.state = 'ready')
order by v.id
limit @max_rows;

