-- name: InsertBlockVolume :one
with source as (
    select b.id, b.workspace_id, b.region, b.ec2_snapshot_id, b.bytes
    from block_volume_snapshots b
    where b.id = sqlc.narg(source_snapshot_id)::uuid and b.state = 'ready' and b.ec2_snapshot_id is not null
    for share
)
insert into block_volumes (workspace_id, connection_id, region, size_gib, target_gib, iops, throughput,
                           source_snapshot_id, source_ec2_snapshot_id)
select w.id, w.connection_id, s.region, sized.gib, sized.gib, @iops::integer, @throughput::integer, s.id, s.ec2_snapshot_id
from workspaces w
left join source s on s.workspace_id = w.id
cross join lateral (
    select greatest(@size_gib::integer, coalesce(ceil(s.bytes / 1073741824.0), 0)::integer) as gib
) sized
where w.id = @workspace_id and (sqlc.narg(source_snapshot_id)::uuid is null or s.id is not null)
returning id;

-- name: LockContainerBlockVolume :one
select v.id, v.state, v.ec2_volume_id, v.epoch, v.attach_host_id, v.holder_container_id, v.holder_boot_id, v.released_at,
       v.mounted_at, v.formatted_at, v.source_snapshot_id, v.delete_requested_at, h.state as holder_state, ch.boot_id
from containers c
join databases d on d.workload_id = c.workload_id and d.deleted_at is null
join hosts ch on ch.id = c.host_id and ch.database_id = d.id
join block_volumes v on v.id = d.block_volume_id
left join containers h on h.id = v.holder_container_id
where c.id = @container_id and c.host_id = @host_id and c.state in ('starting', 'ready', 'draining')
for update of v;

-- name: GrantBlockVolume :one
update block_volumes
set holder_container_id = @container_id, holder_boot_id = null, released_at = null, mounted_at = null,
    epoch = epoch + 1, state = 'attached', version = version + 1,
    wait = null, failure_code = null, failure_message = null, failed_at = null, blocked_at = null, attempts = 0, retry_at = null
where id = @id
returning epoch;

-- name: ForgetBlockVolumeMount :exec
update block_volumes set mounted_at = null, holder_boot_id = null where id = @id;

-- name: MarkBlockVolumeMounted :execrows
update block_volumes v
set formatted_at = coalesce(v.formatted_at, now()), mounted_at = now(), holder_boot_id = h.boot_id, version = v.version + 1,
    wait = null, failure_code = null, failure_message = null, failed_at = null, blocked_at = null, attempts = 0, retry_at = null
from containers c
join hosts h on h.id = c.host_id
join databases d on d.workload_id = c.workload_id and d.id = h.database_id
where v.holder_container_id = @container_id and v.epoch = @epoch and v.attach_host_id = @host_id
  and v.state = 'attached' and v.released_at is null and d.block_volume_id = v.id and h.boot_id <> ''
  and c.id = v.holder_container_id and c.host_id = v.attach_host_id and c.state <> 'stopped';

-- name: ReleaseBlockVolume :one
update block_volumes v
set released_at = coalesce(v.released_at, now()), state = 'released',
    version = v.version + case when v.state = 'attached' then 1 else 0 end
from containers c
join hosts h on h.id = c.host_id
join databases d on d.workload_id = c.workload_id and d.id = h.database_id
where v.holder_container_id = @container_id and v.epoch = @epoch and v.attach_host_id = @host_id
  and d.block_volume_id = v.id
  and v.state in ('attached', 'released') and c.id = v.holder_container_id and c.host_id = v.attach_host_id
returning v.id;

-- name: SetBlockVolumeGrowFailure :one
update block_volumes
set failure_code = 'filesystem_not_grown', failure_message = @message, failed_at = now()
where holder_container_id = @container_id and epoch = @epoch and attach_host_id = @host_id
  and state = 'attached' and released_at is null
  and (failure_code is null or failure_code = 'filesystem_not_grown')
returning id;

-- name: ClearBlockVolumeGrowFailure :one
update block_volumes
set failure_code = null, failure_message = null, failed_at = null
where holder_container_id = @container_id and epoch = @epoch and attach_host_id = @host_id
  and failure_code = 'filesystem_not_grown'
returning id;

-- name: SetBlockVolumeTarget :execrows
update block_volumes
set target_gib = @target_gib
where id = @id and target_gib < @target_gib and state <> 'lost' and delete_requested_at is null;

-- name: RequestBlockVolumeDelete :execrows
update block_volumes v set delete_requested_at = coalesce(v.delete_requested_at, now())
where v.id = @id
  and not exists (select 1 from databases d where d.block_volume_id = v.id and d.deleted_at is null);

-- name: RequestWorkspaceBlockVolumeDeletes :execrows
update block_volumes v set delete_requested_at = now()
where v.workspace_id = @workspace_id and v.delete_requested_at is null
  and (not @platform_only::bool or v.connection_id is null)
  and not exists (select 1 from databases d where d.block_volume_id = v.id and d.deleted_at is null);

-- name: WorkspaceBlockVolumesInUse :many
select v.id, d.id as database_id
from block_volumes v
join databases d on d.block_volume_id = v.id and d.deleted_at is null
where v.workspace_id = @workspace_id
order by v.id;

-- name: WorkspaceBlockStorage :one
select ((select count(*) from block_volumes v where v.workspace_id = @workspace_id)
      + (select count(*) from block_volume_snapshots s where s.workspace_id = @workspace_id))::bigint as remaining;

-- name: WorkspaceBlockStorageConnections :many
select v.connection_id::uuid as connection_id from block_volumes v
where v.workspace_id = @workspace_id and v.connection_id is not null
union
select s.connection_id::uuid from block_volume_snapshots s
where s.workspace_id = @workspace_id and s.connection_id is not null;

-- name: AbandonWorkspaceBlockVolumes :many
delete from block_volumes v
where v.workspace_id = @workspace_id and v.connection_id = @connection_id::uuid and v.delete_requested_at is not null
returning v.id, v.ec2_volume_id, v.region;

-- name: AbandonWorkspaceBlockVolumeSnapshots :many
delete from block_volume_snapshots s
where s.workspace_id = @workspace_id and s.connection_id = @connection_id::uuid and s.state = 'deleting'
returning s.id, s.ec2_snapshot_id, s.region;

-- name: WorkspaceBlockVolumeFailures :many
select v.id, v.state, v.ec2_volume_id, v.failure_code, v.failure_message
from block_volumes v
where v.workspace_id = @workspace_id and v.failure_code is not null
order by v.id;

-- name: BlockVolumeExists :one
select exists (select 1 from block_volumes v where v.id = @id);

-- name: HostBlockVolumes :many
select v.id, v.holder_container_id as container_id, v.ec2_volume_id, v.size_gib, v.epoch
from block_volumes v
where v.attach_host_id = @host_id and v.state = 'attached' and v.released_at is null
  and v.holder_container_id is not null and v.ec2_volume_id is not null and v.mounted_at is not null
order by v.id;

-- name: ActiveBlockVolumes :many
with candidates as (
    select v.id from block_volumes v
    where v.state in ('creating', 'attaching', 'detaching', 'deleting', 'lost') or v.delete_requested_at is not null
       or v.target_gib > v.size_gib or v.blocked_at is not null or v.failure_code is not null
    union
    select d.block_volume_id from containers c
    join databases d on d.workload_id = c.workload_id
    where c.state in ('starting', 'ready') and c.host_id is not null and d.block_volume_id is not null
    union
    select v.id from block_volumes v
    join hosts h on h.id = v.attach_host_id
    where h.state in ('lost', 'retired')
)
select v.id, v.workspace_id, v.connection_id, v.region, v.zone, v.ec2_volume_id, v.size_gib, v.target_gib, v.iops,
       v.throughput, v.state, v.version, v.attach_host_id, v.wait, v.failure_code, v.attempts, v.source_ec2_snapshot_id,
       v.unseen, final.id as final_snapshot_id, final.state as final_state, final.ec2_snapshot_id as final_ec2_snapshot_id,
       (v.blocked_at is not null)::bool as blocked,
       (v.delete_requested_at is not null)::bool as delete_requested,
       (v.delete_called_at is not null)::bool as delete_called,
       (hc.id is null or hc.state = 'stopped')::bool as holder_stopped,
       (v.detach_at is not null)::bool as detach_called,
       coalesce(extract(epoch from now() - v.detach_at), 0)::float8 as detaching_seconds,
       ah.instance_id as attach_instance_id,
       coalesce(ah.state in ('lost', 'retired'), false)::bool as attach_host_gone,
       d.id as database_id,
       want.host_id as want_host_id, wh.instance_id as want_instance_id,
       wh.region as want_region, wh.availability_zone as want_zone,
       exists (select 1 from block_volume_snapshots s where s.block_volume_id = v.id and s.state = 'creating')::bool as snapshot_pending
from candidates k
join block_volumes v on v.id = k.id
left join containers hc on hc.id = v.holder_container_id
left join hosts ah on ah.id = v.attach_host_id
left join databases d on d.block_volume_id = v.id
left join lateral (
    select c.host_id
    from containers c
    join hosts bound on bound.id = c.host_id and bound.database_id = d.id
    where c.workload_id = d.workload_id and d.deleted_at is null and c.state in ('starting', 'ready')
    order by c.created_at desc
    limit 1
) want on true
left join hosts wh on wh.id = want.host_id
left join block_volume_snapshots final on final.id = (
    select s.id from block_volume_snapshots s
    where s.block_volume_id = v.id and s.kind = 'final'
    order by s.id desc
    limit 1
)
where v.id > @after and (v.retry_at is null or v.retry_at <= now())
  and (v.state in ('creating', 'attaching', 'detaching', 'deleting', 'lost')
       or v.delete_requested_at is not null or v.blocked_at is not null or v.failure_code is not null
       or (v.state in ('pending', 'available') and want.host_id is not null)
       or (v.state in ('attached', 'released')
           and (v.target_gib > v.size_gib or ah.state in ('lost', 'retired')
                or (want.host_id is not null and want.host_id <> v.attach_host_id))))
order by v.id
limit @max_rows;

-- name: MoveBlockVolume :execrows
update block_volumes
set state = @to_state, version = version + 1,
    region = coalesce(sqlc.narg(region), region),
    zone = coalesce(sqlc.narg(zone), zone),
    ec2_volume_id = coalesce(sqlc.narg(ec2_volume_id), ec2_volume_id),
    size_gib = coalesce(sqlc.narg(size_gib), size_gib),
    target_gib = greatest(target_gib, coalesce(sqlc.narg(size_gib), size_gib)),
    attach_host_id = case when @unattached::bool then null else coalesce(sqlc.narg(attach_host_id), attach_host_id) end,
    holder_container_id = case when @unattached::bool then null else holder_container_id end,
    holder_boot_id = case when @unattached::bool then null else holder_boot_id end,
    released_at = case when @unattached::bool then null else released_at end,
    mounted_at = case when @unattached::bool then null else mounted_at end,
    formatted_at = case when @formatted::bool then coalesce(formatted_at, now()) else formatted_at end,
    wait = null, failure_code = sqlc.narg(failure_code), failure_message = sqlc.narg(failure_message),
    failed_at = case when sqlc.narg(failure_code)::text is null then null else now() end,
    detach_at = case when @to_state::text = 'detaching' then detach_at end,
    blocked_at = null, unseen = 0, unseen_at = null, attempts = 0, retry_at = null
where id = @id and state = @from_state and version = @version;

-- name: NoteBlockVolumeDetachCalled :exec
update block_volumes set detach_at = coalesce(detach_at, now())
where id = @id and state = 'detaching' and version = @version;

-- name: SetBlockVolumeWait :exec
update block_volumes
set wait = @wait, attempts = attempts + case when @counted::bool then 1 else 0 end,
    failure_code = case when @counted::bool then null else failure_code end,
    failure_message = case when @counted::bool then null else failure_message end,
    failed_at = case when @counted::bool then null else failed_at end,
    retry_at = now() + make_interval(secs => @delay_seconds::float8)
where id = @id and state = @state and version = @version;

-- name: SetBlockVolumeFailure :exec
update block_volumes
set wait = null, failure_code = @code, failure_message = @message, failed_at = now(), blocked_at = null, attempts = attempts + 1,
    retry_at = now() + make_interval(secs => @delay_seconds::float8)
where id = @id and state = @state and version = @version;

-- name: NoteBlockVolumeBlocked :one
update block_volumes
set blocked_at = coalesce(blocked_at, now()), wait = null,
    failure_code = case when coalesce(blocked_at, now()) <= now() - make_interval(secs => @grace_seconds::float8) then @code else failure_code end,
    failure_message = case when coalesce(blocked_at, now()) <= now() - make_interval(secs => @grace_seconds::float8) then @message else failure_message end,
    failed_at = case when coalesce(blocked_at, now()) <= now() - make_interval(secs => @grace_seconds::float8) then coalesce(failed_at, now()) else failed_at end
where id = @id and state = @state and version = @version
returning (failure_code is not null and failure_code = @code)::bool as failed;

-- name: NoteBlockVolumeUnseen :one
-- EC2 may not show a volume it just created, so one missing answer proves
-- nothing: gone is true only after several passes spread over the floor.
update block_volumes
set unseen = unseen + 1, unseen_at = coalesce(unseen_at, now())
where id = @id and state = @state and version = @version
returning (unseen >= @passes::integer and unseen_at <= now() - make_interval(secs => @floor_seconds::float8))::bool as gone;

-- name: NoteBlockVolumeSeen :exec
update block_volumes set unseen = 0, unseen_at = null where id = @id and unseen > 0;

-- name: NoteBlockVolumeDeleteCalled :exec
update block_volumes set delete_called_at = coalesce(delete_called_at, now())
where id = @id and state = @state and version = @version;

-- name: DeferBlockVolume :exec
update block_volumes set retry_at = now() + make_interval(secs => @delay_seconds::float8)
where id = @id and state = @state and version = @version;

-- name: ClearBlockVolumeTrouble :exec
update block_volumes
set wait = null, failure_code = null, failure_message = null, failed_at = null, blocked_at = null, attempts = 0, retry_at = null,
    unseen = 0, unseen_at = null
where id = @id and state = @state and version = @version;

-- name: ClearBlockVolumeWait :exec
update block_volumes set wait = null where id = @id and state = @state and version = @version and wait is not null;

-- name: DeleteBlockVolumeRow :execrows
delete from block_volumes where id = @id and state = @state and version = @version;

-- name: TryBlockVolumeLock :one
select pg_try_advisory_lock(hashtextextended('storage.block_volumes', 0))::bool;

-- name: ReleaseBlockVolumeLock :exec
select pg_advisory_unlock(hashtextextended('storage.block_volumes', 0));

-- name: BlockStorageGroups :many
select v.connection_id, v.region::text as region from block_volumes v where v.region is not null
union
select s.connection_id, s.region from block_volume_snapshots s;

-- name: KnownBlockVolumes :many
select id from block_volumes where id = any(@ids::uuid[]);
