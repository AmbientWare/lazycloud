alter table pod_addresses add column public_id uuid;

create unique index pod_addresses_public on pod_addresses (public_id) where public_id is not null;

create function observe_public_pod_aliases() returns trigger
language plpgsql as $$
begin
    perform publish_changes(c.workspace_id, c.items) from (
        select n.workspace_id, jsonb_agg(jsonb_build_object(
            'topic', 'databases', 'change', 'updated', 'resource_id', database_root(n.workload_id))) as items
        from new_rows n
        join old_rows o on o.workspace_id = n.workspace_id and o.index = n.index
        where o.public_id is distinct from n.public_id and database_root(n.workload_id) is not null
        group by n.workspace_id
    ) c;
    return null;
end $$;

create trigger pod_addresses_updated after update on pod_addresses
    referencing old table as old_rows new table as new_rows for each statement execute function observe_public_pod_aliases();
