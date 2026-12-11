-- The releases that can still start containers: the active release of a
-- workload and app that are not deleted, a live preview, and a release with
-- containers or tasks under way. An image one of them pins is in use.
create view live_releases as
select w.active_release_id as id from workloads w
join apps a on a.id = w.app_id
where w.desired_state <> 'deleted' and a.state <> 'deleted' and w.active_release_id is not null
union
select release_id from previews where stopped_at is null
union
select release_id from containers where state <> 'stopped' and release_id is not null
union
select release_id from tasks where status in ('queued', 'running');

-- The references those releases pin and the ones containers that have not
-- stopped run.
create view live_image_references as
select r.spec -> 'image' ->> 'reference' as reference from releases r join live_releases l on l.id = r.id
union
select image_reference from containers where state <> 'stopped' and image_reference is not null;

-- How the workspace came to hold the image: it resolved the definition
-- (built), published a container's filesystem, or the platform copied an
-- image there to convert it (mirror). A mirror the workspace then resolves
-- or publishes itself becomes that kind.
alter table workspace_images
    add column kind text not null default 'built' check (kind in ('built', 'filesystem', 'mirror'));

update workspace_images w
set kind = case when i.dockerfile like '# The filesystem of a sandbox container%' then 'filesystem' else 'mirror' end
from images i
where i.digest = w.image_digest
  and (i.dockerfile like '# The filesystem of a sandbox container%' or i.dockerfile ~ '^FROM \S+@sha256:[0-9a-f]{64}\n$');

-- References a deleted image stored in the registry for its workspace alone.
-- The layer sweep deletes each from the registry once nothing live uses it,
-- then its row.
create table image_reference_deletions (
    reference text primary key,
    created_at timestamptz not null default now()
);
