-- name: InsertImage :one
-- Returns no row when the image exists. With no conflict target it also
-- waits out a concurrent first insert, which would otherwise collide on
-- the id index that an ON CONFLICT (digest) does not arbitrate.
insert into images (digest, id, dockerfile, python_version, architecture, build_secrets, build_gpu)
values (@digest, @id, @dockerfile, @python_version, @architecture, @build_secrets, @build_gpu)
on conflict do nothing
returning id;

-- name: GrantImage :exec
insert into workspace_images (workspace_id, image_digest, kind)
values (@workspace_id, @image_digest, @kind)
on conflict (workspace_id, image_digest) do update set kind = excluded.kind
where workspace_images.kind = 'mirror' and excluded.kind <> 'mirror';

-- name: WorkspaceImage :one
-- The workspace's view of an image: its own rebuild, else the global one,
-- and whether each has layer rows.
select * from workspace_image_views where workspace_id = @workspace_id and id = @id;

-- name: ListWorkspaceImages :many
select * from workspace_image_views
where workspace_id = @workspace_id and kind <> 'mirror'
  and (sqlc.narg(cursor_at)::timestamptz is null
       or (created_at, id) < (sqlc.narg(cursor_at)::timestamptz, sqlc.narg(cursor_id)::text))
order by created_at desc, id desc
limit @max_rows;

-- name: LockWorkspaceImage :one
select i.digest, i.dockerfile, i.architecture, i.reference as shared_reference, w.reference, w.kind
from workspace_images w
join images i on i.digest = w.image_digest
where w.workspace_id = @workspace_id and i.id = @id
for update of w;

-- name: WorkspaceBuilding :one
select id from image_builds
where image_digest = @image_digest and workspace_id = @workspace_id and state = 'building'
order by id limit 1;

-- name: ImageHolder :one
select a.name as app, w.kind, w.name as workload,
       coalesce(c.id::text, '')::text as container_id, coalesce(h.snapshot_id::text, '')::text as snapshot_id
from held_releases h
join releases r on r.id = h.id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
left join lateral (
    select id from containers where release_id = r.id and state <> 'stopped' order by id limit 1
) c on true
where a.workspace_id = @workspace_id and r.spec -> 'image' ->> 'image_id' = @id::text
order by c.id is null, h.snapshot_id is not null, r.id, h.snapshot_id
limit 1;

-- name: DropWorkspaceImages :many
with dropped as (
    delete from workspace_images w
    where w.workspace_id = @workspace_id
      and (w.image_digest = @image_digest or (w.kind = 'mirror' and w.image_digest = any(@mirrors::bytea[])))
    returning w.workspace_id, w.image_digest, w.reference
)
select reference from dropped
union
select v.reference from workspace_image_revisions v join dropped d using (workspace_id, image_digest);

-- name: QueueReferenceDeletions :exec
with unused as (
    delete from image_reference_uses where reference = any(@refs::text[])
)
insert into image_reference_deletions (reference)
select unnest(@refs::text[])
on conflict do nothing;

-- name: DequeueReference :exec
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
with retained as (
    insert into workspace_image_revisions (workspace_id, image_digest, reference)
    select w.workspace_id, w.image_digest, w.reference from workspace_images w
    where w.workspace_id = @workspace_id and w.image_digest = @image_digest and w.reference <> @reference::text
    on conflict do nothing
)
update workspace_images w set reference = @reference::text, ready_at = now()
where w.workspace_id = @workspace_id and w.image_digest = @image_digest;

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

-- name: WorkspaceImageBuildSecrets :one
select array(select jsonb_object_keys(i.build_secrets))::text[] as secrets
from images i
join workspace_images w on w.image_digest = i.digest
where w.workspace_id = @workspace_id and i.id = @id;

-- name: ImageBuildGPU :one
select build_gpu from images where digest = @digest;

-- name: SourceRegistered :one
select exists (select 1 from source_objects where workspace_id = @workspace_id and sha256 = @sha256)::bool;

-- name: ImageOf :one
select i.digest, i.python_version, i.architecture,
       exists (select 1 from image_reference_layers r where r.reference = @reference)::bool as converted,
       exists (select 1 from workspace_images w
               where w.workspace_id = @workspace_id and w.image_digest = i.digest and w.kind = 'filesystem')::bool as filesystem
from images i where i.id = @id;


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
