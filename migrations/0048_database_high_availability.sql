alter table databases add column high_availability boolean not null default false;

update databases set high_availability = true where replicas > 0;

-- A standby always runs outside its primary's zone.
update databases set avoid_zone = place_zone, place_zone = null where place_zone is not null;

drop view database_facts;

create or replace view database_places as
select d.id as database_id,
       coalesce(v.region, d.place_region) as region,
       v.zone,
       (case when v.zone is null then d.avoid_zone end) as avoid_zone
from databases d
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
