alter table block_volume_snapshots
    drop constraint block_volume_snapshots_kind_check,
    add constraint block_volume_snapshots_kind_check check (kind in ('scheduled', 'manual', 'upgrade', 'final'));

-- While upgrade_to is set, major_version becomes it once upgrade_backup_id
-- holds the stopped database's data.
alter table databases
    add column upgrade_from integer,
    add column upgrade_to integer,
    add column upgrade_started_at timestamptz,
    add column upgrade_backup_id uuid references block_volume_snapshots (id) on delete set null,
    add column upgrade_failure text not null default '',
    add constraint databases_upgrade_check check ((upgrade_from is null) = (upgrade_to is null) and upgrade_to > upgrade_from);

create index databases_upgrade_backup on databases (upgrade_backup_id) where upgrade_backup_id is not null;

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
       d.replica_of, d.high_availability, d.primary_id, d.sync_state, d.cluster_epoch,
       coalesce(v.region, launched.region) as region,
       coalesce(v.zone, launched.availability_zone) as zone,
       coalesce(root.upgrade_to, d.upgrade_to) as upgrade_to
from databases d
left join databases root on root.id = d.replica_of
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

alter table database_node_reports add column memory_used_bytes bigint not null default 0;
