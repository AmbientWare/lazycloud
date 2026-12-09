create table database_credentials (
    id uuid primary key default uuidv7(),
    database_id uuid not null references databases (id) on delete cascade,
    name text not null check (name ~ '^[a-z](?:[a-z0-9_]{0,29}[a-z0-9])?$'),
    access text not null check (access in ('admin', 'read_write', 'read_only')),
    is_default boolean not null,
    password bytea not null,
    verifier text not null,
    version bigint not null,
    created_at timestamptz not null default now(),
    rotated_at timestamptz not null default now(),
    unique (database_id, name),
    check (not is_default or (name = 'default' and access = 'admin'))
);

create unique index database_credentials_default on database_credentials (database_id) where is_default;

alter table databases
    add column credentials_version bigint not null default 0,
    add column engine_password bytea;

alter table database_node_reports
    add column credentials_applied bigint not null default 0,
    add column credentials_failed text[] not null default '{}';

create function observe_database_credentials() returns trigger
language plpgsql as $$
begin
    if tg_op = 'DELETE' then
        perform publish_changes(c.workspace_id, c.items) from (
            select d.workspace_id, jsonb_agg(distinct jsonb_build_object(
                'topic', 'databases', 'change', 'updated', 'resource_id', d.id)) as items
            from old_rows o
            join databases d on d.id = o.database_id and d.deleted_at is null
            group by d.workspace_id
        ) c;
    else
        perform publish_changes(c.workspace_id, c.items) from (
            select d.workspace_id, jsonb_agg(distinct jsonb_build_object(
                'topic', 'databases', 'change', 'updated', 'resource_id', d.id)) as items
            from new_rows n
            join databases d on d.id = n.database_id and d.deleted_at is null
            group by d.workspace_id
        ) c;
    end if;
    return null;
end $$;

create trigger database_credentials_created after insert on database_credentials
    referencing new table as new_rows for each statement execute function observe_database_credentials();
create trigger database_credentials_updated after update on database_credentials
    referencing new table as new_rows for each statement execute function observe_database_credentials();
create trigger database_credentials_deleted after delete on database_credentials
    referencing old table as old_rows for each statement execute function observe_database_credentials();

create function observe_database_node_credentials() returns trigger
language plpgsql as $$
begin
    perform publish_changes(c.workspace_id, c.items) from (
        select d.workspace_id, jsonb_agg(distinct jsonb_build_object(
            'topic', 'databases', 'change', 'updated', 'resource_id', coalesce(d.replica_of, d.id))) as items
        from new_rows n
        join old_rows o on o.database_id = n.database_id
        join databases d on d.id = n.database_id and d.deleted_at is null
        where o.credentials_applied <> n.credentials_applied
           or o.credentials_failed <> n.credentials_failed or o.container_id <> n.container_id
        group by d.workspace_id
    ) c;
    return null;
end $$;

create trigger database_node_reports_credentials after update on database_node_reports
    referencing old table as old_rows new table as new_rows for each statement execute function observe_database_node_credentials();

-- What the agent's last Hello said its containers can run, by name.
alter table hosts add column agent_features text[] not null default '{}';
