-- name: InsertBlockVolumeSnapshot :one
insert into block_volume_snapshots (workspace_id, connection_id, region, block_volume_id, database_id, database_name, engine,
                                    major_version, kind, expires_at)
select v.workspace_id, v.connection_id, v.region, v.id, root.id, root.name, root.engine, root.major_version,
       @kind::text, sqlc.narg(expires_at)::timestamptz
from block_volumes v
join databases node on node.block_volume_id = v.id
join databases root on root.id = coalesce(node.replica_of, node.id)
where v.id = @block_volume_id and v.ec2_volume_id is not null and v.region is not null
  and v.formatted_at is not null
  and v.state not in ('creating', 'deleting', 'lost')
returning id;

-- name: ExpireFailedVolumeBackups :exec
update block_volume_snapshots set expires_at = now()
where block_volume_id = @block_volume_id and kind <> 'final' and state = 'failed' and expires_at is null;

-- name: BlockVolumeSnapshotProgress :one
select (ec2_snapshot_id is not null)::bool as taken, state,
       (taken_at < now() - make_interval(secs => @limit_seconds::float8))::bool as overdue
from block_volume_snapshots where id = @id;

-- name: DropUntakenBlockVolumeSnapshot :execrows
update block_volume_snapshots set state = 'deleting', expires_at = now()
where id = @id and state = 'creating' and ec2_snapshot_id is null;

-- name: DropUntakenBlockVolumeSnapshotsOf :many
update block_volume_snapshots set state = 'deleting', expires_at = now()
where block_volume_id = @block_volume_id and state = 'creating' and ec2_snapshot_id is null
returning id;

-- name: MakeBlockVolumeSnapshotFinal :one
update block_volume_snapshots set kind = 'final', expires_at = null
where id = @id and state in ('creating', 'ready')
returning database_id, state;

-- name: ListBlockVolumeSnapshots :many
select s.id, s.block_volume_id, s.database_id, s.database_name, s.engine, s.major_version, s.kind, s.state, s.taken_at,
       s.expires_at, s.bytes, coalesce(s.data_bytes, s.bytes) as data_bytes
from block_volume_snapshots s
where s.workspace_id = @workspace_id and s.state <> 'deleting'
  and (sqlc.narg(before)::uuid is null or s.id < sqlc.narg(before)::uuid)
  and (sqlc.narg(id)::uuid is null or s.id = sqlc.narg(id)::uuid)
  and (sqlc.narg(database_id)::uuid is null or s.database_id = sqlc.narg(database_id)::uuid)
order by s.id desc
limit @max_rows;

-- name: LockBlockVolumeSnapshot :one
select s.id from block_volume_snapshots s where s.id = @id and s.workspace_id = @workspace_id for update;

-- name: MarkBlockVolumeSnapshotDeleting :execrows
update block_volume_snapshots s
set state = 'deleting', expires_at = least(s.expires_at, now())
where s.id = @id and s.workspace_id = @workspace_id and s.state <> 'deleting'
  and not exists (
      select 1 from block_volumes v where v.source_snapshot_id = s.id and v.state in ('pending', 'creating'));

-- name: MarkWorkspaceBlockVolumeSnapshotsDeleting :execrows
update block_volume_snapshots set state = 'deleting', expires_at = least(expires_at, now())
where workspace_id = @workspace_id and state <> 'deleting'
  and (not @platform_only::bool or connection_id is null);

-- name: ExpireDatabaseBackups :exec
update block_volume_snapshots set expires_at = now()
where database_id = @database_id and kind <> 'final' and state <> 'deleting'
  and (expires_at is null or expires_at > now());

-- name: ExpireDatabaseBackupsButLatest :many
with latest as (
    select s.id from block_volume_snapshots s
    where s.database_id = @database_id and s.kind <> 'final' and s.state = 'ready'
    order by s.id desc limit 1
), expired as (
    update block_volume_snapshots s set expires_at = now()
    where s.database_id = @database_id and s.kind <> 'final' and s.state <> 'deleting'
      and not exists (select 1 from latest l where l.id = s.id)
      and (s.expires_at is null or s.expires_at > now())
)
select l.id from latest l;

-- name: ExpireSupersededBackups :execrows
update block_volume_snapshots s set expires_at = now()
where s.database_id = any(@databases::uuid[])
  and s.kind <> 'final' and s.state in ('ready', 'failed') and s.expires_at is null
  and (select count(*) from block_volume_snapshots newer
       where newer.database_id = s.database_id and newer.kind <> 'final' and newer.state = 'ready'
         and newer.expires_at is null and newer.id > s.id)
      >= case when s.state = 'failed' then 1 else @keep::integer end;

-- name: ExpireBlockVolumeSnapshots :exec
-- A backup a restore holds locked is skipped until that restore commits and
-- its volume shows here.
with due as (
    select b.id from block_volume_snapshots b
    where b.expires_at < now() and b.state in ('ready', 'failed')
    for update skip locked
)
update block_volume_snapshots s
set state = 'deleting'
from due
where s.id = due.id
  and not exists (
      select 1 from block_volumes v where v.source_snapshot_id = s.id and v.state in ('pending', 'creating'))
  and not exists (
      select 1 from block_volumes v
      where v.id = s.block_volume_id and s.kind = 'final' and v.delete_requested_at is not null);

-- name: ActiveBlockVolumeSnapshots :many
select s.id, s.workspace_id, s.connection_id, s.region, s.ec2_snapshot_id, s.state, s.kind,
       (s.blocked_at is not null)::bool as blocked,
       v.ec2_volume_id, v.state as volume_state, d.id as database_id,
       (v.holder_container_id is null or (v.released_at is not null and hc.state = 'stopped'))::bool as volume_free
from block_volume_snapshots s
left join block_volumes v on v.id = s.block_volume_id
left join containers hc on hc.id = v.holder_container_id
left join databases d on d.block_volume_id = v.id
where s.state in ('creating', 'deleting') and s.id > @after
order by s.id
limit @max_rows;

-- name: RecordBlockVolumeSnapshotID :exec
update block_volume_snapshots set ec2_snapshot_id = @ec2_snapshot_id
where id = @id and state in ('creating', 'deleting') and ec2_snapshot_id is null;

-- name: NoteBlockVolumeSnapshotUnseen :one
update block_volume_snapshots
set blocked_at = coalesce(blocked_at, now())
where id = @id and state = 'creating'
returning (blocked_at <= now() - make_interval(secs => @grace_seconds::float8))::bool as overdue;

-- name: RetryBlockVolumeSnapshot :exec
update block_volume_snapshots set state = 'creating', ec2_snapshot_id = null, blocked_at = null, taken_at = now()
where id = @id and state = 'failed';

-- name: FinishBlockVolumeSnapshot :exec
with done as (
    update block_volume_snapshots f set state = @to_state, bytes = sqlc.narg(bytes), data_bytes = sqlc.narg(data_bytes)
    where f.id = @id and f.state = 'creating'
    returning f.database_id, f.kind, f.state
)
update block_volume_snapshots s set expires_at = now()
from done
where done.kind = 'final' and done.state = 'ready' and s.database_id = done.database_id
  and s.kind <> 'final' and s.state <> 'deleting' and (s.expires_at is null or s.expires_at > now());

-- name: DeleteBlockVolumeSnapshotRow :exec
delete from block_volume_snapshots where id = @id and state = 'deleting';

-- name: KnownBlockVolumeSnapshots :many
select id from block_volume_snapshots where id = any(@ids::uuid[]);
