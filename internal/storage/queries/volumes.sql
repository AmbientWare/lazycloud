-- name: WorkspaceBucket :one
-- The connected account the workspace lives in, null for the platform's,
-- and its bucket once it has one.
select w.connection_id, b.bucket, b.region
from workspaces w
left join workspace_buckets b on b.workspace_id = w.id
where w.id = @workspace_id;

-- name: BucketByName :one
select b.bucket, b.region, w.connection_id
from workspace_buckets b
join workspaces w on w.id = b.workspace_id
where b.bucket = @bucket;

-- name: InsertWorkspaceBucket :one
-- The workspace's recorded bucket: this one, or the one another server
-- recorded first.
insert into workspace_buckets (workspace_id, bucket, region)
values (@workspace_id, @bucket, @region)
on conflict (workspace_id) do update set workspace_id = excluded.workspace_id
returning bucket, region;

-- name: ReadWorkspacePeerKey :one
select volume_peer_key from workspaces where id = @workspace_id;

-- name: WorkspacePeerKey :one
-- The workspace's volume peer key: this one, or the one another server
-- made first.
update workspaces set volume_peer_key = coalesce(volume_peer_key, @key::bytea)
where id = @workspace_id
returning volume_peer_key;

-- name: DeleteWorkspaceBucket :exec
delete from workspace_buckets where workspace_id = @workspace_id;

-- name: InsertVolumes :exec
insert into volumes (workspace_id, name) select @workspace_id, unnest(@names::text[])
on conflict (workspace_id, name) where state = 'active' do nothing;

-- name: ActiveVolume :one
select id, name, size_bytes, size_measured_at, created_at
from volumes
where workspace_id = @workspace_id and name = @name and state = 'active';

-- name: LockActiveVolume :one
select id from volumes
where workspace_id = @workspace_id and name = @name and state = 'active'
for update;

-- name: ShareActiveVolumes :many
select id, name from volumes
where workspace_id = @workspace_id and name = any(@names::text[]) and state = 'active'
order by id
for share;

-- name: ListVolumes :many
select id, name, size_bytes, size_measured_at, created_at
from volumes
where workspace_id = @workspace_id and state = 'active' and name > @after::text
order by name
limit @max_rows;

-- name: VolumeUsers :many
-- Workloads whose active release mounts one of the named platform volumes.
select (m.spec ->> 'name')::text as volume, a.name as app, w.kind, w.name as workload
from apps a
join workloads w on w.app_id = a.id
join releases r on r.id = w.active_release_id
cross join lateral jsonb_array_elements(coalesce(r.spec -> 'volumes', '[]'::jsonb)) as m(spec)
where a.workspace_id = @workspace_id and a.state <> 'deleted' and w.desired_state = 'active'
  and m.spec -> 'cloud_bucket' is null
  and (m.spec ->> 'name') = any(@names::text[])
order by a.name, w.kind, w.name;

-- name: LiveMountOfVolume :one
-- A container that mounts the volume and has not stopped.
select c.id
from volume_mounts vm
join containers c on c.id = vm.container_id
where vm.volume_id = @volume_id and c.state <> 'stopped'
limit 1;

-- name: MarkVolumeDeleting :exec
update volumes set state = 'deleting', deleted_at = now() where id = @id;

-- name: InsertVolumeMounts :exec
insert into volume_mounts (volume_id, container_id) select unnest(@volume_ids::uuid[]), @container_id
on conflict do nothing;

-- name: DeletingVolumes :many
select v.id, b.bucket, b.region, w.connection_id
from volumes v
join workspaces w on w.id = v.workspace_id
left join workspace_buckets b on b.workspace_id = v.workspace_id
where v.state = 'deleting'
order by v.deleted_at
limit @max_rows;

-- name: DeleteVolumeRow :exec
delete from volumes where id = @id and state = 'deleting';

-- name: VolumesToMeasure :many
select v.id, b.bucket, b.region, w.connection_id
from volumes v
join workspaces w on w.id = v.workspace_id
join workspace_buckets b on b.workspace_id = v.workspace_id
where v.state = 'active'
  and (v.size_checked_at is null or v.size_checked_at < now() - make_interval(secs => @every_seconds::float8))
order by v.size_checked_at nulls first
limit @max_rows;

-- name: RecordVolumeSize :exec
update volumes set size_bytes = @size_bytes, size_measured_at = now(), size_checked_at = now() where id = @id;

-- name: NoteVolumeNotMeasured :exec
update volumes set size_checked_at = now() where id = @id;

-- name: HostMountWorkspaces :many
-- Workspaces whose volumes the host's live containers mount, or whose disks
-- its containers hold and have not released, which includes a stopped
-- holder still publishing its final generation.
select c.workspace_id
from containers c
where c.host_id = @host_id and c.state <> 'stopped'
  and exists (select 1 from volume_mounts vm where vm.container_id = c.id)
union
select c.workspace_id
from disks d
join containers c on c.id = d.holder_container_id
where c.host_id = @host_id and d.released_at is null and d.state = 'active'
  and (c.state <> 'stopped' or c.stop_reason is distinct from 'host_lost');

-- name: InsertStorageGrant :exec
insert into storage_grants (access_key_id, workspace_id, host_id, expires_at)
values (@access_key_id, @workspace_id, @host_id, @expires_at);

-- name: ExpiredStorageGrants :many
select access_key_id from storage_grants
where expires_at < now()
order by expires_at
limit @max_rows;

-- name: DeleteStorageGrant :exec
delete from storage_grants where access_key_id = @access_key_id;

-- name: ClaimOrphanCheck :one
-- A workspace bucket whose orphaned prefixes were not checked for an hour.
update workspace_buckets b
set orphans_checked_at = now()
from workspaces w
where w.id = b.workspace_id and b.workspace_id = (
    select o.workspace_id from workspace_buckets o
    where o.orphans_checked_at is null or o.orphans_checked_at < now() - interval '1 hour'
    order by o.orphans_checked_at nulls first
    limit 1
    for update skip locked
)
returning b.workspace_id, b.bucket, b.region, w.connection_id;

-- name: KnownVolumes :many
select id from volumes where id = any(@ids::uuid[]);

-- name: KnownDisks :many
select id from disks where id = any(@ids::uuid[]);

-- name: VolumeTrace :one
select volume_ids::uuid[] as volume_ids, paths::text[] as paths, recorded_at
from volume_traces
where workload_id = @workload_id and workspace_id = @workspace_id;

-- name: RecordVolumeTrace :exec
-- Stores the reads of the volumes the container mounts in the workspace, in
-- their order, unless a trace of the workload younger than max_age_seconds
-- is stored.
with reads as (
    select i.volume_id, p.path, i.n
    from unnest(@volume_ids::uuid[]) with ordinality as i (volume_id, n)
    join unnest(@paths::text[]) with ordinality as p (path, n) using (n)
    join volume_mounts m on m.volume_id = i.volume_id and m.container_id = @container_id
    join volumes v on v.id = i.volume_id and v.workspace_id = @workspace_id
)
insert into volume_traces (workload_id, workspace_id, volume_ids, paths)
select @workload_id, @workspace_id, array_agg(volume_id order by n), array_agg(path order by n)
from reads
having count(*) > 0
on conflict (workload_id) do update
set volume_ids = excluded.volume_ids, paths = excluded.paths, recorded_at = now()
where volume_traces.recorded_at < now() - make_interval(secs => @max_age_seconds::float8);
