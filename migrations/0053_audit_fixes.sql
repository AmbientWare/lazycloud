alter table usage_cursors add column held bigint;

drop index billing_balances_live;
create index billing_balances_live on billing_balances (user_id) where accrued_nanos <> 0 or live_containers > 0;

delete from schedules s
using workloads w, apps a
where w.id = s.workload_id and a.id = w.app_id
  and (w.desired_state = 'deleted' or a.state = 'deleted');

alter table tasks add column logs_pruned boolean not null default false;

alter table container_logs add column workspace_id uuid;
alter table container_logs add column workload_id uuid;
alter table container_logs add column writer xid8;
alter table container_logs alter column writer set default pg_current_xact_id();

alter table containers add column disk_wait_at timestamptz;

create function scale_holds(c containers) returns boolean
language sql stable parallel safe
return c.purpose = 'serve' and exists (
    select 1 from pod_states s where s.workload_id = c.workload_id and s.replicas is not null
);

alter table tasks add column submitted_by uuid references users (id) on delete set null;

alter table volumes add column size_checked_at timestamptz;
update volumes set size_checked_at = size_measured_at;
drop index volumes_measured;
create index volumes_measured on volumes (size_checked_at nulls first) where state = 'active';

alter table hosts
    add column runs_docker boolean,
    add column checkpoints boolean;

create function joined_architecture(h hosts) returns text
language sql stable parallel safe
return case when h.token_hash is not null then h.architecture else '' end;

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

create view live_image_references as
select r.spec -> 'image' ->> 'reference' as reference from releases r join live_releases l on l.id = r.id
union
select image_reference from containers where state <> 'stopped' and image_reference is not null;

alter table workspace_images
    add column kind text not null default 'built' check (kind in ('built', 'filesystem', 'mirror'));

update workspace_images w
set kind = case when i.dockerfile like '# The filesystem of a sandbox container%' then 'filesystem' else 'mirror' end
from images i
where i.digest = w.image_digest
  and (i.dockerfile like '# The filesystem of a sandbox container%' or i.dockerfile ~ '^FROM \S+@sha256:[0-9a-f]{64}\n$');

create table image_reference_deletions (
    reference text primary key,
    created_at timestamptz not null default now()
);

create view held_releases as
select id, null::uuid as snapshot_id from live_releases
union all
select s.release_id, s.id from memory_snapshots s
join releases r on r.id = s.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where s.state = 'available' and not s.automatic and w.desired_state <> 'deleted' and a.state <> 'deleted';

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

alter table images add column unheld_since timestamptz check (unheld_since is null or reference is not null);

create index images_unheld on images (unheld_since) where unheld_since is not null;

alter table host_data_links add column admits boolean not null default false;

create function drop_invalid_index(name text) returns void
language plpgsql as $$
begin
    if exists (select 1 from pg_index where indexrelid = to_regclass(name) and not indisvalid) then
        execute format('drop index %I', name);
    end if;
end $$;

create view workspace_image_views as
select w.workspace_id, w.kind, i.digest, i.id, i.python_version, i.architecture,
       coalesce(w.reference, i.reference) as reference, i.reference as global_reference,
       i.created_at, coalesce(w.ready_at, i.ready_at) as ready_at,
       exists (select 1 from image_reference_layers r where r.reference = coalesce(w.reference, i.reference)) as converted,
       exists (select 1 from image_reference_layers r where r.reference = i.reference) as global_converted
from images i
join workspace_images w on w.image_digest = i.digest;

create function backup_stored(s block_volume_snapshots) returns boolean
language sql stable parallel safe
return s.state = 'ready' or coalesce(s.data_bytes, s.bytes) is not null;

create function run_share(ran_seconds float8, all_runs_seconds float8, entry_seconds float8) returns float8
language sql immutable parallel safe
return ran_seconds / greatest(entry_seconds, all_runs_seconds);
