-- held is what a source whose billed amount changes in steps held when its
-- cursor was last written: an account's seats, a database volume's bytes, a
-- disk's attached bytes. A pass that reads another amount bills the time up
-- to itself at this one.
alter table usage_cursors add column held bigint;

-- A seat cursor says how many seats its account held, and seats start at the
-- pass that first sees them.
delete from usage_cursors where source_kind = 'seats';

-- Each metering pass zeroes the accounts it metered no container for.
drop index billing_balances_live;
create index billing_balances_live on billing_balances (user_id) where accrued_nanos <> 0 or live_containers > 0;

-- A schedule ends with its function. Deleting an app or a function keeps
-- their rows for task history, so the cascade never removed these.
delete from schedules s
using workloads w, apps a
where w.id = s.workload_id and a.id = w.app_id
  and (w.desired_state = 'deleted' or a.state = 'deleted');

-- Logs and request records are kept for the retention of their workspace's
-- plan, read when they are pruned. Every column here is nullable or has a
-- constant default, so no table is rewritten and a server of the previous
-- release, which names none of them, keeps writing. 0054 builds the indexes.

-- A task's lines go together once the task ended longer ago than the
-- retention. logs_pruned marks a task whose lines are gone, so pruning
-- visits each ended task once.
alter table tasks add column logs_pruned boolean not null default false;

-- A container output line carries its workspace, whose plan decides how
-- long it is kept, and its workload, so a workload's lines are read without
-- walking its containers. writer orders the lines of a workload's
-- containers as a task log line's does. Lines without a workspace were
-- written before it was recorded and are kept seven days.
alter table container_logs add column workspace_id uuid;
alter table container_logs add column workload_id uuid;
alter table container_logs add column writer xid8;
alter table container_logs alter column writer set default pg_current_xact_id();

-- When storage first refused a starting container a disk another container
-- holds: the container is placed, has its image and waits only for the disk.
alter table containers add column disk_wait_at timestamptz;

-- A pod scaled to a count holds its serving containers: they stop when the
-- count changes, not when their timeout passes.
create function scale_holds(c containers) returns boolean
language sql stable parallel safe
return c.purpose = 'serve' and exists (
    select 1 from pod_states s where s.workload_id = c.workload_id and s.replicas is not null
);

-- The user whose request admitted the task or, for a task another task
-- spawned, the root of its call graph; null when no user did, as for a cron
-- occurrence.
alter table tasks add column submitted_by uuid references users (id) on delete set null;

-- size_checked_at is when storage last tried to measure a volume, and
-- size_measured_at when it last could. Volumes are measured in the order of
-- the try, so one that cannot be measured does not hold the others back.
alter table volumes add column size_checked_at timestamptz;
update volumes set size_checked_at = size_measured_at;
drop index volumes_measured;
create index volumes_measured on volumes (size_checked_at nulls first) where state = 'active';

-- What the host's agent last said its containers can do: run docker_enabled
-- containers, and checkpoint and restore. Null while the host has not said,
-- as before its first session and on an agent that does not report it.
alter table hosts
    add column runs_docker boolean,
    add column checkpoints boolean;

-- The architecture a host's agent reported when it joined, and '' for a host
-- that has not joined, whose architecture column still holds its default.
create function joined_architecture(h hosts) returns text
language sql stable parallel safe
return case when h.token_hash is not null then h.architecture else '' end;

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

-- The releases that keep an image in use: one that can still start
-- containers, and one a sandbox can be restored into from a memory snapshot
-- while its workload and app are not deleted. snapshot_id is that snapshot.
create view held_releases as
select id, null::uuid as snapshot_id from live_releases
union all
select s.release_id, s.id from memory_snapshots s
join releases r on r.id = s.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where s.state = 'available' and not s.automatic and w.desired_state <> 'deleted' and a.state <> 'deleted';

-- The images somebody holds: a workspace resolved it and has not deleted
-- it, a build of it runs, a held release pins it, or something live runs
-- its shared copy.
create view held_images as
select image_digest as digest from workspace_images
union
select image_digest from image_builds where state = 'building'
union
select i.digest from images i
join releases r on r.spec -> 'image' ->> 'image_id' = i.id
join held_releases h on h.id = r.id
union
select i.digest from images i join live_image_references l on l.reference = i.reference;

-- When the layer sweep first saw a published image unheld: outside
-- held_images, with its shared copy not published or started within the
-- grace period. The sweep clears it once the image is held again, and takes
-- the shared copy from an image that stays unheld through a grace period:
-- reference goes null, so the image builds again when next resolved, and
-- the copy is queued in image_reference_deletions.
alter table images add column unheld_since timestamptz check (unheld_since is null or reference is not null);

create index images_unheld on images (unheld_since) where unheld_since is not null;

-- image_reference_deletions also takes a repository, a reference with no
-- digest: the sweep deletes everything the registry stores in it. A deleted
-- workspace's repositories are queued that way.

-- Whether the host's agent answers a held request before its body is sent.
-- An edge relaying to the host holds a body only then. An edge from before
-- this column writes links without it, so a link it creates says false.
alter table host_data_links add column admits boolean not null default false;
