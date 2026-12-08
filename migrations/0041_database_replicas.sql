alter table databases
    add column replica_of uuid,
    add column replicas integer not null default 0,
    add column replica_zone text not null default 'same',
    add column primary_id uuid,
    add column sync_state text,
    add column cluster_epoch bigint not null default 0,
    add column place_region text,
    add column place_zone text,
    add column avoid_zone text;

update databases set primary_id = id, sync_state = case when engine = 'postgres' then 'solo' end;

-- The checks and foreign keys are added unvalidated, which reads no row
-- under the lock that blocks every reader and writer. The next migration
-- validates them in its own transaction, under a lock that blocks neither.
alter table databases
    drop constraint databases_name_check,
    add constraint databases_name_check check (
        name ~ (case when replica_of is null then '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'
                     else '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?_r[1-9][0-9]*$' end)) not valid,
    add constraint databases_replica_of_fkey foreign key (replica_of) references databases (id) not valid,
    add constraint databases_primary_id_fkey foreign key (primary_id) references databases (id) not valid,
    add constraint databases_replicas_check check (replicas in (0, 1)) not valid,
    add constraint databases_replica_zone_check check (replica_zone in ('same', 'different')) not valid,
    add constraint databases_sync_state_check check (sync_state in ('solo', 'sync')) not valid,
    add constraint databases_root_check check (
        (replica_of is null) = (primary_id is not null)
        and (replica_of is null or (replicas = 0 and cluster_epoch = 0))
        and (sync_state is not null) = (replica_of is null and engine = 'postgres')) not valid,
    add constraint databases_placement_check check (
        (place_zone is null or avoid_zone is null)
        and (place_region is not null or (place_zone is null and avoid_zone is null))) not valid;

drop index databases_live_name;
create unique index databases_live_name on databases (workspace_id, name) where deleted_at is null and replica_of is null;
create unique index databases_live_replica on databases (replica_of) where replica_of is not null and deleted_at is null;

create function database_root(workload uuid) returns uuid
language sql stable parallel safe
return (select coalesce(d.replica_of, d.id) from databases d where d.workload_id = workload and d.deleted_at is null);

alter table pod_addresses
    drop constraint pod_addresses_workload_id_key,
    add column alias text,
    add constraint pod_addresses_alias_check check (alias ~ '^[a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?$') not valid;

create unique index pod_addresses_pod on pod_addresses (workload_id) where alias is null;
create unique index pod_addresses_alias on pod_addresses (workspace_id, alias) where alias is not null;
create index pod_addresses_alias_workload on pod_addresses (workload_id) where alias is not null;

update pod_addresses p set alias = d.name
from databases d
where d.workload_id = p.workload_id and d.deleted_at is null;

create view database_places as
select d.id as database_id,
       coalesce(v.region, d.place_region) as region,
       coalesce(v.zone, d.place_zone) as zone,
       (case when v.zone is null then d.avoid_zone end) as avoid_zone
from databases d
left join block_volumes v on v.id = d.block_volume_id;

create or replace function observe_databases() returns trigger
language plpgsql as $$
begin
    if tg_op = 'INSERT' then
        perform publish_changes(c.workspace_id, c.items) from (
            select n.workspace_id, jsonb_agg(jsonb_build_object(
                'topic', 'databases',
                'change', case when n.replica_of is null then 'created' else 'updated' end,
                'resource_id', coalesce(n.replica_of, n.id))) as items
            from new_rows n group by n.workspace_id
        ) c;
    else
        perform publish_changes(c.workspace_id, c.items) from (
            select n.workspace_id, jsonb_agg(jsonb_build_object(
                'topic', 'databases',
                'change', case when n.deleted_at is not null and n.replica_of is null then 'deleted' else 'updated' end,
                'resource_id', coalesce(n.replica_of, n.id))) as items
            from new_rows n
            join old_rows o on o.id = n.id
            where o.block_volume_id is distinct from n.block_volume_id or o.deleted_at is distinct from n.deleted_at
               or o.announced_phase <> n.announced_phase or o.announced_reason <> n.announced_reason
               or o.replicas <> n.replicas or o.primary_id is distinct from n.primary_id
               or o.sync_state is distinct from n.sync_state
            group by n.workspace_id
        ) c;
    end if;
    return null;
end $$;

create or replace function observe_database_volumes() returns trigger
language plpgsql as $$
begin
    perform publish_changes(c.workspace_id, c.items) from (
        select d.workspace_id, jsonb_agg(jsonb_build_object(
            'topic', 'databases', 'change', 'updated', 'resource_id', coalesce(d.replica_of, d.id))) as items
        from new_rows n
        join old_rows o on o.id = n.id
        join databases d on d.block_volume_id = n.id and d.deleted_at is null
        where o.size_gib <> n.size_gib or o.target_gib <> n.target_gib
        group by d.workspace_id
    ) c;
    return null;
end $$;

create or replace view database_facts as
select d.id, d.workspace_id, d.name, d.workload_id, d.block_volume_id, d.engine, d.major_version, d.mode,
       d.restored_from, d.created_at, d.announced_phase, d.announced_reason,
       w.desired_state,
       coalesce(r.spec -> 'pod' -> 'database' ->> 'size', '')::text as size,
       coalesce(r.start_failures, 0)::integer as start_failures,
       live.id as container_id,
       coalesce(live.state, '')::text as container_state,
       coalesce(live.release_id <> w.active_release_id, false)::boolean as superseded,
       exists (select 1 from containers c where c.workload_id = d.workload_id and c.state = 'draining')::boolean as draining,
       exists (select 1 from containers c where c.workload_id = d.workload_id and c.ready_at is not null)::boolean as served,
       coalesce(failed.exit_message, '')::text as start_failure,
       coalesce(v.state, '')::text as volume_state,
       coalesce(v.size_gib, 0)::integer as volume_gib,
       coalesce(v.target_gib, 0)::integer as volume_target_gib,
       coalesce(v.failure_code, '')::text as volume_failure_code,
       coalesce(v.failure_message, '')::text as volume_failure_message,
       d.replica_of, d.replicas, d.replica_zone, d.primary_id, d.sync_state, d.cluster_epoch,
       coalesce(v.region, launched.region) as region,
       coalesce(v.zone, launched.availability_zone) as zone
from databases d
join workloads w on w.id = d.workload_id
left join releases r on r.id = w.active_release_id
left join block_volumes v on v.id = d.block_volume_id
left join hosts launched on launched.database_id = d.id and launched.phase in ('provisioning', 'booting', 'joining', 'ready')
left join lateral (
    select c.id, c.state, c.release_id from containers c
    where c.workload_id = d.workload_id and c.state in ('pending', 'starting', 'ready')
    order by c.id desc limit 1
) live on true
left join lateral (
    select c.exit_message from containers c
    where c.workload_id = d.workload_id and c.stop_reason in ('start_failed', 'crashed', 'out_of_memory', 'exited')
    order by c.id desc limit 1
) failed on r.start_failures > 0
where d.deleted_at is null;
