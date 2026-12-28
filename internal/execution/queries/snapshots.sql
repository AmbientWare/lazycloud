-- name: LockSnapshotSource :one
select c.id, c.host_id, c.release_id::uuid as release_id, c.state, c.purpose, w.kind, r.spec,
       h.checkpoints as host_checkpoints, h.processor as host_processor
from containers c
join releases r on r.id = c.release_id
join workloads w on w.id = r.workload_id
left join hosts h on h.id = c.host_id
where c.id = @id and c.workspace_id = @workspace_id
for share of c;

-- name: InsertSnapshot :one
insert into memory_snapshots (id, workspace_id, release_id, container_id, automatic, state, traceparent, processor)
values (coalesce(sqlc.narg('id')::uuid, uuidv7()), @workspace_id, @release_id, @container_id, @automatic, 'pending', sqlc.narg('traceparent')::text,
        sqlc.narg('processor'))
returning id, created_at;

-- name: SnapshotView :one
select id, container_id, release_id, workspace_id, automatic, state, failure, size_bytes, sha256, created_at, finished_at
from memory_snapshots where id = @id;

-- name: PendingSnapshotsOnHost :many
select s.id, s.workspace_id, s.container_id::uuid as container_id, s.automatic, s.created_at, r.spec, s.traceparent
from memory_snapshots s
join containers c on c.id = s.container_id
join releases r on r.id = s.release_id
where c.host_id = @host_id and c.state in ('ready', 'draining') and s.state = 'pending'
order by s.id;

-- name: FinishSnapshot :one
update memory_snapshots s
set state = @state, failure = sqlc.narg('failure'), size_bytes = sqlc.narg('size_bytes'),
    sha256 = sqlc.narg('sha256'), finished_at = now()
from containers c
where s.id = @id and s.state = 'pending' and c.id = s.container_id and c.id = @container_id and c.host_id = @host_id
returning s.id;

-- name: FailStaleSnapshots :many
update memory_snapshots s
set state = 'failed', failure = 'the container stopped or the snapshot timed out', finished_at = now()
where s.id in (
    select p.id from memory_snapshots p
    left join containers c on c.id = p.container_id
    where p.state = 'pending'
      and (c.id is null or c.state = 'stopped' or p.created_at < now() - make_interval(secs => @deadline_seconds::float8))
    order by p.id
    limit 100
    for update of p skip locked
)
returning s.id;

-- name: TakeAutomaticSnapshots :many
insert into memory_snapshots (workspace_id, release_id, container_id, automatic, state, failure, finished_at, traceparent, processor)
select distinct on (c.release_id, h.processor) c.workspace_id, c.release_id, c.id, true,
       case when h.checkpoints is false then 'failed' else 'pending' end,
       case when h.checkpoints is false then @host_cannot::text end,
       case when h.checkpoints is false then now() end,
       sqlc.narg('traceparent')::text, h.processor
from containers c
join releases r on r.id = c.release_id
join hosts h on h.id = c.host_id
where c.state = 'ready' and c.purpose = 'serve' and r.spec ? 'checkpoint'
  and not exists (select 1 from previews p where p.release_id = c.release_id and p.changes_sha256 is not null)
  and not coalesce((r.spec ->> 'docker_enabled')::boolean, false)
  and not exists (
      select 1 from memory_snapshots s
      where s.release_id = c.release_id and s.automatic
        and (s.state <> 'failed' and s.processor is not distinct from h.processor
             or h.checkpoints is false and s.container_id = c.id)
  )
order by c.release_id, h.processor, (h.checkpoints is false), c.ready_at, c.id
limit 100
on conflict (release_id, processor) where automatic and state <> 'failed' do nothing
returning container_id::uuid as container_id, state, (select h.host_id from containers h where h.id = container_id)::uuid as host_id;

-- name: RestoreSnapshot :one
select s.id, s.sha256::text as sha256, s.automatic, s.workspace_id
from containers c
left join hosts h on h.id = c.host_id
join memory_snapshots s on s.id = c.snapshot_id
    or (c.snapshot_id is null and c.purpose = 'serve' and s.release_id = c.release_id and s.automatic
        and s.processor is not distinct from h.processor
        and not exists (select 1 from previews p where p.release_id = c.release_id and p.changes_sha256 is not null))
where c.id = @container_id and s.state = 'available'
order by (s.id = c.snapshot_id) desc, s.created_at desc
limit 1;

-- name: RecordRestoreFailed :exec
update memory_snapshots set state = 'failed', failure = 'restore failed: ' || @reason::text
where id = @id and automatic and state = 'available';

-- name: SnapshotOfWorkspace :one
select s.id, s.release_id, s.state, coalesce(s.processor, '')::text as processor from memory_snapshots s where s.id = @id and s.workspace_id = @workspace_id
for share of s;

-- name: LockSnapshot :exec
select 1 from memory_snapshots where id = @id and workspace_id = @workspace_id for update;

-- name: SnapshotForDelete :one
select s.state, exists (
    select 1 from containers c
    where c.release_id = s.release_id and c.state in ('pending', 'starting')
      and (c.snapshot_id = s.id or (s.automatic and c.snapshot_id is null and c.purpose = 'serve'))
) as restoring
from memory_snapshots s where s.id = @id and s.workspace_id = @workspace_id;

-- name: SnapshotsOfDeletedWorkloads :many
select s.id, s.workspace_id
from memory_snapshots s
join releases r on r.id = s.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where (w.desired_state = 'deleted' or a.state = 'deleted') and s.state <> 'pending'
  and not exists (
      select 1 from containers c
      where c.release_id = s.release_id and c.state in ('pending', 'starting')
  )
order by s.id
limit @row_limit;

-- name: DeleteSnapshot :exec
delete from memory_snapshots where id = @id;

-- name: InsertFilesystemImage :one
insert into filesystem_images (workspace_id, container_id, state) values (@workspace_id, @container_id, 'publishing')
returning id;

-- name: PendingFilesystemImagesOnHost :many
select f.id, f.container_id, f.workspace_id, f.created_at
from filesystem_images f
join containers c on c.id = f.container_id
where c.host_id = @host_id and c.state in ('ready', 'draining') and f.state = 'publishing'
order by f.id;

-- name: FinishFilesystemImage :one
update filesystem_images f
set state = @state, image_id = sqlc.narg('image_id'), failure = sqlc.narg('failure'), finished_at = now()
from containers c
where f.id = @id and f.state = 'publishing' and c.id = f.container_id and c.id = @container_id and c.host_id = @host_id
returning f.id, f.workspace_id;

-- name: FilesystemImageView :one
select id, workspace_id, state, image_id, failure from filesystem_images where id = @id;

-- name: FailStaleFilesystemImages :many
update filesystem_images f
set state = 'failed', failure = 'the container stopped or publishing timed out', finished_at = now()
where f.id in (
    select p.id from filesystem_images p
    join containers c on c.id = p.container_id
    where p.state = 'publishing'
      and (c.state = 'stopped' or p.created_at < now() - make_interval(secs => @deadline_seconds::float8))
    order by p.id
    limit 100
    for update of p skip locked
)
returning f.id;
