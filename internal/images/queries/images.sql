-- name: InsertImage :one
-- Returns no row when the image exists. With no conflict target it also
-- waits out a concurrent first insert, which would otherwise collide on
-- the id index that an ON CONFLICT (digest) does not arbitrate.
insert into images (digest, id, dockerfile, python_version, architecture, build_secrets, build_gpu)
values (@digest, @id, @dockerfile, @python_version, @architecture, @build_secrets, @build_gpu)
on conflict do nothing
returning id;

-- name: GrantImage :exec
-- A mirror the workspace then resolves or publishes itself becomes that
-- kind.
insert into workspace_images (workspace_id, image_digest, kind)
values (@workspace_id, @image_digest, @kind)
on conflict (workspace_id, image_digest) do update set kind = excluded.kind
where workspace_images.kind = 'mirror' and excluded.kind <> 'mirror';

-- name: WorkspaceImage :one
-- The workspace's view of an image: its own rebuild, else the global one,
-- and whether each has layer rows.
select i.digest, i.id, i.python_version, i.architecture, w.kind,
       coalesce(w.reference, i.reference) as reference, i.reference as global_reference,
       i.created_at, coalesce(w.ready_at, i.ready_at) as ready_at,
       exists (select 1 from image_reference_layers r where r.reference = coalesce(w.reference, i.reference))::bool as converted,
       exists (select 1 from image_reference_layers r where r.reference = i.reference)::bool as global_converted
from images i
join workspace_images w on w.image_digest = i.digest
where w.workspace_id = @workspace_id and i.id = @id;

-- name: ListWorkspaceImages :many
-- The images the workspace built or published, newest first, each as
-- WorkspaceImage reads it. Mirrors are the platform's and are left out.
select i.digest, i.id, i.python_version, i.architecture, w.kind,
       coalesce(w.reference, i.reference) as reference, i.reference as global_reference,
       i.created_at, coalesce(w.ready_at, i.ready_at) as ready_at,
       exists (select 1 from image_reference_layers r where r.reference = coalesce(w.reference, i.reference))::bool as converted,
       exists (select 1 from image_reference_layers r where r.reference = i.reference)::bool as global_converted
from images i
join workspace_images w on w.image_digest = i.digest
where w.workspace_id = @workspace_id and w.kind <> 'mirror'
  and (sqlc.narg(cursor_at)::timestamptz is null
       or (i.created_at, i.id) < (sqlc.narg(cursor_at)::timestamptz, sqlc.narg(cursor_id)::text))
order by i.created_at desc, i.id desc
limit @max_rows;

-- name: LockWorkspaceImage :one
-- The workspace's hold on an image, locked while it is deleted.
select i.digest, i.dockerfile, i.architecture, i.reference as shared_reference, w.reference, w.kind
from workspace_images w
join images i on i.digest = w.image_digest
where w.workspace_id = @workspace_id and i.id = @id
for update of w;

-- name: WorkspaceBuilding :one
-- The running build of an image that the workspace started.
select id from image_builds
where image_digest = @image_digest and workspace_id = @workspace_id and state = 'building'
order by id limit 1;

-- name: ImageHolder :one
-- What keeps an image of the workspace in use: a release that can still
-- start containers pins it, or one whose workload is not deleted has a
-- memory snapshot a sandbox can be restored from. A release with a
-- container that has not stopped comes first; an id is empty when there is
-- none.
select a.name as app, w.kind, w.name as workload,
       coalesce(c.id::text, '')::text as container_id, coalesce(s.id::text, '')::text as snapshot_id
from releases r
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
left join lateral (
    select id from containers where release_id = r.id and state <> 'stopped' order by id limit 1
) c on true
left join lateral (
    select id from memory_snapshots
    where release_id = r.id and state = 'available' and not automatic
      and w.desired_state <> 'deleted' and a.state <> 'deleted'
    order by id limit 1
) s on true
where a.workspace_id = @workspace_id and r.spec -> 'image' ->> 'image_id' = @id::text
  and (s.id is not null or exists (select 1 from live_releases l where l.id = r.id))
order by c.id is null, s.id is not null, r.id
limit 1;

-- name: DropWorkspaceImages :many
-- Ends the workspace's hold on an image and on the mirrors the platform
-- made of it there, and returns the references they published for the
-- workspace alone.
delete from workspace_images
where workspace_id = @workspace_id
  and (image_digest = @image_digest or (kind = 'mirror' and image_digest = any(@mirrors::bytea[])))
returning reference;

-- name: QueueReferenceDeletions :exec
-- Hands references to the layer sweep to delete from the registry, and ends
-- the grace period their last use gave their layers.
with unused as (
    delete from image_reference_uses where reference = any(@refs::text[])
)
insert into image_reference_deletions (reference)
select unnest(@refs::text[])
on conflict do nothing;

-- name: KeepReference :exec
-- A reference published again is no longer the sweep's to delete.
delete from image_reference_deletions where reference = @reference;

-- name: WorkspaceOnCustomerHosts :one
-- A workspace bound to a connected AWS account runs its builds there.
select (connection_id is not null)::bool from workspaces where id = @id;

-- name: LockImage :one
select digest, id, python_version, architecture, reference, created_at, ready_at
from images where digest = @digest for update;

-- name: ActiveBuild :one
-- The build a request joins: the global one, or the workspace's own
-- workspace-scoped build (forced = true).
select id, image_digest, state, failure, created_at, finished_at, traceparent
from image_builds
where image_digest = @image_digest and state = 'building'
  and forced = @forced and (not @forced or workspace_id = @workspace_id);

-- name: LatestBuild :one
select id, image_digest, state, failure, failure_transient, created_at, finished_at, traceparent
from image_builds where image_digest = @image_digest
order by created_at desc, id desc limit 1;

-- name: InsertBuild :one
insert into image_builds (image_digest, state, workspace_id, forced, mirror, context_sha256, registry_auth, deadline_at, traceparent)
values (@image_digest, 'building', @workspace_id, @forced, @mirror, sqlc.narg(context_sha256), sqlc.narg(registry_auth),
        now() + make_interval(secs => @timeout_seconds::float8), sqlc.narg(traceparent)::text)
returning id, image_digest, state, failure, created_at, finished_at;

-- name: WorkspaceBuild :one
-- A build of an image the workspace resolved.
select b.id, b.image_digest, b.state, b.failure, b.created_at, b.finished_at, i.id as image_id
from image_builds b
join images i on i.digest = b.image_digest
join workspace_images w on w.image_digest = b.image_digest and w.workspace_id = @workspace_id
where b.id = @id;

-- name: BuildPhase :one
-- The state of the build's newest container and how many it had.
select coalesce((select c.state from containers c where c.image_build_id = @id order by c.created_at desc, c.id desc limit 1), '')::text as container_state,
       (select count(*) from containers c where c.image_build_id = @id)::int as attempts;

-- name: BuildToStart :one
-- A build and whether host, which runs it, is a platform host.
select b.id, b.state, b.workspace_id, b.forced, b.context_sha256, b.registry_auth, b.deadline_at,
       i.digest, i.dockerfile, i.architecture, i.build_secrets, i.build_gpu,
       exists (select 1 from hosts h where h.id = @host and h.kind = 'platform')::bool as platform_host
from image_builds b
join images i on i.digest = b.image_digest
where b.id = @id;

-- name: LockBuild :one
select id, image_digest, state, workspace_id, forced, mirror, deadline_at, log_bytes, log_lines, created_at, traceparent
from image_builds where id = @id for update;

-- name: SucceedBuild :exec
update image_builds
set state = 'succeeded', registry_auth = null, finished_at = now()
where id = @id;

-- name: FailBuild :exec
update image_builds
set state = 'failed', failure = @failure::text, failure_transient = @transient, registry_auth = null, finished_at = now()
where id = @id;

-- name: PublishWorkspaceImage :exec
with kept as (
    delete from image_reference_deletions where reference = @reference::text
)
update workspace_images set reference = @reference::text, ready_at = now()
where workspace_id = @workspace_id and image_digest = @image_digest;

-- name: CountBuildLogs :exec
update image_builds set log_bytes = log_bytes + @bytes, log_lines = log_lines + @lines where id = @id;

-- name: ResetBuildLogCount :exec
update image_builds set log_bytes = 0, log_lines = 0 where id = @id;

-- name: PublishImage :exec
update images set reference = @reference, ready_at = now() where digest = @digest;

-- name: BuildsToRecover :many
-- Building builds past their deadline or whose newest container stopped.
select b.id, b.image_digest
from image_builds b
where b.state = 'building'
  and (b.deadline_at < now()
       or coalesce((select c.state from containers c where c.image_build_id = b.id
                    order by c.created_at desc, c.id desc limit 1), 'stopped') = 'stopped')
  and b.id > @after_id
order by b.id
limit @batch_size;

-- name: InsertBuildLogs :exec
insert into image_build_logs (build_id, attempt, data, logged_at)
select @build_id, @attempt, unnest(@data::text[]), unnest(@logged_at::timestamptz[]);

-- name: BuildLogsAfter :many
select id, attempt, data, logged_at
from image_build_logs
where build_id = @build_id and id > @after
order by id
limit @max_entries;

-- name: ImageBuildGPU :one
select build_gpu from images where digest = @digest;

-- name: SourceRegistered :one
select exists (select 1 from source_objects where workspace_id = @workspace_id and sha256 = @sha256)::bool;

-- name: ImageOf :one
-- An image and whether reference, a reference of it, has layer rows.
select digest, python_version, architecture,
       exists (select 1 from image_reference_layers r where r.reference = @reference)::bool as converted
from images where id = @id;


-- name: ImageFrames :one
-- The data frames of the converted layers of the image as the workspace
-- runs it. A reference has no layers until every layer is converted.
select coalesce(sum(l.frames), 0)::bigint as frames, count(l.id)::int as layers
from images i
join workspace_images w on w.image_digest = i.digest
join image_reference_layers r on r.reference = coalesce(w.reference, i.reference)
join image_layers l on l.id = r.layer_id
where w.workspace_id = @workspace_id and i.id = @id;

-- name: ImageAndHostArchitecture :one
select i.architecture as image, h.architecture as host
from images i, hosts h
where i.id = @id and h.id = @host;
