alter table apps add column system boolean not null default false;

create table server_heartbeats (
    server_id uuid primary key,
    serving_since timestamptz not null,
    seen_at timestamptz not null
);

alter table hosts
    add column instance_terminated_at timestamptz,
    add column database_id uuid,
    add check (database_id is null
               or (kind in ('platform', 'connection') and market = 'on_demand' and reserve_mode is null));

create unique index hosts_database on hosts (database_id)
    where database_id is not null and phase in ('requested', 'provisioning', 'booting', 'joining', 'ready');

create index hosts_database_failures on hosts (database_id, phase_at)
    where database_id is not null and failure is not null;

alter table cloud_authorizations add column capabilities text[] not null default '{}';

-- The checks on containers and ledger_entries are added unvalidated, which
-- reads no row under the lock that blocks every reader and writer. The next
-- migration validates them in its own transaction, under a lock that blocks
-- neither.
alter table containers
    add column volume_wait_at timestamptz,
    add column volume_ready_at timestamptz,
    add constraint containers_volume_wait_check check (volume_ready_at is null or volume_wait_at is not null) not valid;

alter table ledger_entries
    drop constraint ledger_entries_source_kind_check,
    add constraint ledger_entries_source_kind_check
        check (source_kind in ('container', 'volume', 'artifacts', 'disk', 'egress', 'seats',
                               'database_volume', 'database_backup')) not valid;

create table block_volumes (
    id uuid primary key default uuidv7(),
    workspace_id uuid not null references workspaces (id),
    connection_id uuid references cloud_connections (id),
    region text,
    zone text,
    ec2_volume_id text unique,
    size_gib integer not null check (size_gib > 0),
    target_gib integer not null,
    iops integer not null check (iops > 0),
    throughput integer not null check (throughput > 0),
    state text not null default 'pending' check (state in (
        'pending', 'creating', 'available', 'attaching', 'attached', 'released', 'deleting', 'lost'
    )),
    version bigint not null default 0,
    attach_host_id uuid references hosts (id),
    holder_container_id uuid references containers (id),
    holder_boot_id text,
    released_at timestamptz,
    mounted_at timestamptz,
    epoch bigint not null default 0,
    source_snapshot_id uuid,
    source_ec2_snapshot_id text,
    formatted_at timestamptz,
    wait text check (wait in ('throttled', 'capacity', 'quota')),
    failure_code text,
    failure_message text,
    failed_at timestamptz,
    blocked_at timestamptz,
    unseen integer not null default 0 check (unseen >= 0),
    unseen_at timestamptz,
    attempts integer not null default 0 check (attempts >= 0),
    retry_at timestamptz,
    delete_requested_at timestamptz,
    delete_called_at timestamptz,
    created_at timestamptz not null default now(),
    check (target_gib >= size_gib),
    check (state = 'pending' or (region is not null and zone is not null)),
    check ((source_snapshot_id is null) = (source_ec2_snapshot_id is null)),
    check ((attach_host_id is not null) = (state in ('attaching', 'attached', 'released'))),
    check (holder_container_id is null or state in ('attached', 'released')),
    check (state <> 'attached' or (holder_container_id is not null and released_at is null)),
    check ((unseen = 0) = (unseen_at is null)),
    check ((failure_code is null) = (failure_message is null) and (failure_code is null) = (failed_at is null))
);

create index block_volumes_workspace on block_volumes (workspace_id);
create index block_volumes_connection on block_volumes (connection_id) where connection_id is not null;
create index block_volumes_host on block_volumes (attach_host_id) where attach_host_id is not null;
create unique index block_volumes_holder on block_volumes (holder_container_id) where holder_container_id is not null;
create index block_volumes_source on block_volumes (source_snapshot_id) where source_snapshot_id is not null;
create index block_volumes_work on block_volumes (id)
    where state in ('creating', 'attaching', 'deleting', 'lost') or delete_requested_at is not null or target_gib > size_gib
          or blocked_at is not null or failure_code is not null;

create table block_volume_snapshots (
    id uuid primary key default uuidv7(),
    workspace_id uuid not null references workspaces (id),
    connection_id uuid references cloud_connections (id),
    region text not null,
    block_volume_id uuid references block_volumes (id) on delete set null,
    database_id uuid not null,
    database_name text not null,
    engine text not null check (engine in ('postgres', 'valkey')),
    major_version integer not null check (major_version > 0),
    ec2_snapshot_id text unique,
    kind text not null check (kind in ('scheduled', 'manual', 'final')),
    state text not null default 'creating' check (state in ('creating', 'ready', 'failed', 'deleting')),
    taken_at timestamptz not null default now(),
    expires_at timestamptz,
    bytes bigint check (bytes >= 0),
    blocked_at timestamptz
);

create index block_volume_snapshots_workspace on block_volume_snapshots (workspace_id, taken_at);
create index block_volume_snapshots_connection on block_volume_snapshots (connection_id) where connection_id is not null;
create index block_volume_snapshots_volume on block_volume_snapshots (block_volume_id) where block_volume_id is not null;
create index block_volume_snapshots_database on block_volume_snapshots (database_id);
create index block_volume_snapshots_work on block_volume_snapshots (id) where state in ('creating', 'deleting');
create index block_volume_snapshots_expiry on block_volume_snapshots (expires_at)
    where expires_at is not null and state in ('ready', 'failed');

create table databases (
    id uuid primary key default uuidv7(),
    workspace_id uuid not null references workspaces (id) on delete cascade,
    name text not null check (name ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    workload_id uuid not null unique references workloads (id),
    block_volume_id uuid references block_volumes (id) on delete set null,
    engine text not null check (engine in ('postgres', 'valkey')),
    major_version integer not null check (major_version > 0),
    mode text not null check (mode in ('durable', 'cache')),
    restored_from uuid references block_volume_snapshots (id) on delete set null,
    announced_phase text not null default 'creating',
    announced_reason text not null default '',
    created_at timestamptz not null default now(),
    deleted_at timestamptz,
    check (mode = 'durable' or block_volume_id is null),
    check (deleted_at is not null or mode = 'cache' or block_volume_id is not null)
);

create unique index databases_live_name on databases (workspace_id, name) where deleted_at is null;
create unique index databases_block_volume on databases (block_volume_id) where block_volume_id is not null;

alter table block_volume_snapshots add foreign key (database_id) references databases (id);

create function database_of(workload uuid) returns uuid
language sql stable parallel safe
return (select d.id from databases d where d.workload_id = workload);

create function in_system_app(c containers) returns boolean
language sql stable parallel safe
return exists (select 1 from workloads w join apps a on a.id = w.app_id where w.id = c.workload_id and a.system);

create function observe_databases() returns trigger
language plpgsql as $$
begin
    if tg_op = 'INSERT' then
        perform publish_changes(c.workspace_id, c.items) from (
            select n.workspace_id, jsonb_agg(jsonb_build_object(
                'topic', 'databases', 'change', 'created', 'resource_id', n.id)) as items
            from new_rows n group by n.workspace_id
        ) c;
    else
        perform publish_changes(c.workspace_id, c.items) from (
            select n.workspace_id, jsonb_agg(jsonb_build_object(
                'topic', 'databases',
                'change', case when n.deleted_at is not null then 'deleted' else 'updated' end,
                'resource_id', n.id)) as items
            from new_rows n
            join old_rows o on o.id = n.id
            where o.block_volume_id is distinct from n.block_volume_id or o.deleted_at is distinct from n.deleted_at
               or o.announced_phase <> n.announced_phase or o.announced_reason <> n.announced_reason
            group by n.workspace_id
        ) c;
    end if;
    return null;
end $$;

create trigger databases_created after insert on databases
    referencing new table as new_rows for each statement execute function observe_databases();
create trigger databases_updated after update on databases
    referencing old table as old_rows new table as new_rows for each statement execute function observe_databases();

create function observe_database_volumes() returns trigger
language plpgsql as $$
begin
    perform publish_changes(c.workspace_id, c.items) from (
        select d.workspace_id, jsonb_agg(jsonb_build_object(
            'topic', 'databases', 'change', 'updated', 'resource_id', d.id)) as items
        from new_rows n
        join old_rows o on o.id = n.id
        join databases d on d.block_volume_id = n.id and d.deleted_at is null
        where o.size_gib <> n.size_gib or o.target_gib <> n.target_gib
        group by d.workspace_id
    ) c;
    return null;
end $$;

create trigger block_volumes_updated after update on block_volumes
    referencing old table as old_rows new table as new_rows for each statement execute function observe_database_volumes();

create function observe_database_backups() returns trigger
language plpgsql as $$
begin
    if tg_op = 'INSERT' then
        perform publish_changes(c.workspace_id, c.items) from (
            select n.workspace_id, jsonb_agg(distinct jsonb_build_object(
                'topic', 'databases', 'change', 'updated', 'resource_id', n.database_id)) as items
            from new_rows n group by n.workspace_id
        ) c;
    elsif tg_op = 'DELETE' then
        perform publish_changes(c.workspace_id, c.items) from (
            select o.workspace_id, jsonb_agg(distinct jsonb_build_object(
                'topic', 'databases', 'change', 'updated', 'resource_id', o.database_id)) as items
            from old_rows o group by o.workspace_id
        ) c;
    else
        perform publish_changes(c.workspace_id, c.items) from (
            select n.workspace_id, jsonb_agg(distinct jsonb_build_object(
                'topic', 'databases', 'change', 'updated', 'resource_id', n.database_id)) as items
            from new_rows n
            join old_rows o on o.id = n.id
            where o.state <> n.state or o.bytes is distinct from n.bytes or o.expires_at is distinct from n.expires_at
            group by n.workspace_id
        ) c;
    end if;
    return null;
end $$;

create trigger block_volume_snapshots_created after insert on block_volume_snapshots
    referencing new table as new_rows for each statement execute function observe_database_backups();
create trigger block_volume_snapshots_updated after update on block_volume_snapshots
    referencing old table as old_rows new table as new_rows for each statement execute function observe_database_backups();
create trigger block_volume_snapshots_deleted after delete on block_volume_snapshots
    referencing old table as old_rows for each statement execute function observe_database_backups();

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
       coalesce(v.failure_message, '')::text as volume_failure_message
from databases d
join workloads w on w.id = d.workload_id
left join releases r on r.id = w.active_release_id
left join block_volumes v on v.id = d.block_volume_id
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
