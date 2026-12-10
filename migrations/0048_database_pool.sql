alter table databases add column high_availability boolean not null default false;

update databases set high_availability = true where replicas > 0;

-- A standby always runs outside its primary's zone.
update databases set avoid_zone = place_zone, place_zone = null where place_zone is not null;

alter table hosts add column database_pool boolean not null default false;

update hosts set database_pool = true where database_id is not null;

-- spot_host_id is the serving Spot pool host compute holds room on for a
-- database node that may run on Spot and runs on demand.
alter table containers add column spot_host_id uuid references hosts (id) on delete set null;

-- spot_held_at is when compute first held room for the container on a
-- serving Spot host. Room a container does not move into is released after
-- a bounded wait, and held again only after a backoff from this instant.
alter table containers add column spot_held_at timestamptz;

drop view database_facts;

-- spot is whether the node may run on a Spot pool host: a standby may,
-- except while its primary runs on one, when the standby is the on-demand
-- node the primary hands over to, and except while a resize has yet to
-- reach its primary, when the standby is the node the resize promotes.
create or replace view database_places as
select d.id as database_id,
       coalesce(v.region, d.place_region) as region,
       v.zone,
       (case when v.zone is null then d.avoid_zone end) as avoid_zone,
       (root.primary_id <> d.id
        and not exists (
            select 1
            from databases p
            join containers c on c.workload_id = p.workload_id and c.state in ('starting', 'ready', 'draining')
            join hosts h on h.id = c.host_id and h.market = 'spot'
            where p.id = root.primary_id)
        and not (root.resize_to is not null and exists (
            select 1
            from databases p
            join workloads w on w.id = p.workload_id
            join releases r on r.id = w.active_release_id
            where p.id = root.primary_id
              and r.spec -> 'pod' -> 'database' ->> 'size' is distinct from root.resize_to)))::boolean as spot
from databases d
join databases root on root.id = coalesce(d.replica_of, d.id)
left join block_volumes v on v.id = d.block_volume_id;

-- The checks are added unvalidated, which reads no row under the lock that
-- blocks every reader and writer. The next migration validates them.
alter table databases
    drop constraint databases_root_check,
    drop constraint databases_placement_check,
    drop column replicas,
    drop column replica_zone,
    drop column place_zone,
    add constraint databases_root_check check (
        (replica_of is null) = (primary_id is not null)
        and (replica_of is null or (not high_availability and cluster_epoch = 0))
        and (sync_state is not null) = (replica_of is null and engine = 'postgres')) not valid,
    add constraint databases_placement_check check (place_region is not null or avoid_zone is null) not valid;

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
               or o.high_availability <> n.high_availability or o.primary_id is distinct from n.primary_id
               or o.sync_state is distinct from n.sync_state
            group by n.workspace_id
        ) c;
    end if;
    return null;
end $$;

create view database_facts as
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
       d.replica_of, d.high_availability, d.primary_id, d.sync_state, d.cluster_epoch,
       coalesce(v.region, launched.region) as region,
       coalesce(v.zone, launched.availability_zone) as zone
from databases d
join workloads w on w.id = d.workload_id
left join releases r on r.id = w.active_release_id
left join block_volumes v on v.id = d.block_volume_id
left join lateral (
    select c.id, c.state, c.release_id, coalesce(c.host_id, c.capacity_host_id) as host_id from containers c
    where c.workload_id = d.workload_id and c.state in ('pending', 'starting', 'ready')
    order by c.id desc limit 1
) live on true
left join hosts launched on launched.id = live.host_id and launched.phase in ('provisioning', 'booting', 'joining', 'ready')
left join lateral (
    select c.exit_message from containers c
    where c.workload_id = d.workload_id and c.stop_reason in ('start_failed', 'crashed', 'out_of_memory', 'exited')
    order by c.id desc limit 1
) failed on r.start_failures > 0
where d.deleted_at is null;

drop index hosts_database;
drop index hosts_database_failures;

-- A pool host is bought on demand or on Spot; a stopped or hibernated
-- reserve is never one.
alter table hosts
    drop column database_id,
    add constraint hosts_database_pool_check
        check (not database_pool or (kind in ('platform', 'connection') and market is not null and reserve_mode is null));

-- Each database's engine runs as a uid no image assigns and no other
-- database holds while either has a container that has not stopped: a host
-- that remaps user namespaces runs the uid as the same host identity in
-- every container. A new database takes the lowest uid no live database and
-- no unstopped container of a deleted one holds, so the range only has to
-- cover the databases alive at once. The lock holds until the creating
-- transaction ends, and each statement of a volatile function sees what
-- committed before it, so two creates never take the same uid.
create function free_engine_uid() returns integer
language plpgsql volatile as $$
declare
    uid integer;
begin
    perform pg_advisory_xact_lock(hashtextextended('database-engine-uids', 0));
    with held as materialized (
        select d.engine_uid as uid from databases d
        where d.engine_uid is not null and (d.deleted_at is null or exists (
            select from databases n join containers c on c.workload_id = n.workload_id
            where coalesce(n.replica_of, n.id) = d.id and c.state <> 'stopped'))
    )
    select u into uid from generate_series(1048577, 2097151) u
    where not exists (select from held where held.uid = u)
    order by u limit 1;
    if uid is null then
        raise exception 'every database engine uid is held';
    end if;
    return uid;
end
$$;

alter table databases add column engine_uid integer;

update databases d set engine_uid = 1048576 + n.n
from (select id, row_number() over (partition by deleted_at is null order by id)::integer as n
      from databases where replica_of is null) n
where d.id = n.id;

alter table databases alter column engine_uid set default free_engine_uid();

alter table databases add constraint databases_engine_uid_check check ((replica_of is null) = (engine_uid is not null));

create unique index databases_live_engine_uid on databases (engine_uid) where deleted_at is null;

-- A database node bills at its own rate class: database for the primary and
-- database_standby for the standby. The next migration validates the checks.
alter table containers
    drop constraint containers_rate_class_check,
    add constraint containers_rate_class_check
        check (rate_class in ('auto', 'pinned', 'non_preemptible', 'pinned_non_preemptible',
                              'database', 'database_standby')) not valid;

alter table ledger_entries
    drop constraint ledger_entries_rate_class_check,
    add constraint ledger_entries_rate_class_check
        check (rate_class in ('auto', 'pinned', 'non_preemptible', 'pinned_non_preemptible',
                              'database', 'database_standby')) not valid;
