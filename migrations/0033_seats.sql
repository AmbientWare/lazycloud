alter table ledger_entries
    alter column workspace_id drop not null,
    add column seats integer not null default 0 check (seats >= 0),
    add column seat_nanos bigint not null default 0 check (seat_nanos >= 0),
    drop constraint ledger_entries_source_kind_check,
    add constraint ledger_entries_source_kind_check
        check (source_kind in ('container', 'volume', 'artifacts', 'disk', 'egress', 'seats')),
    drop constraint ledger_entries_category_check,
    add constraint ledger_entries_category_check
        check (category in ('image-build', 'volume', 'artifacts', 'disk', 'seats')),
    add constraint ledger_entries_workspace_check check ((workspace_id is null) = (source_kind = 'seats'));

alter table ledger_entries alter column cost_nanos set expression as (
    container_nanos + cpu_nanos + memory_nanos + gpu_nanos + storage_nanos + attached_nanos + egress_nanos + seat_nanos);

alter table billing_hours
    add column seat_nanos bigint not null default 0 check (seat_nanos between 0 and cost_nanos),
    add column seat_paid_nanos bigint not null default 0,
    add check (seat_paid_nanos between 0 and seat_nanos);

create or replace function observe_ledger_entries() returns trigger
language plpgsql as $$
begin
    perform publish_changes(c.workspace_id, c.items) from (
        select n.workspace_id, jsonb_build_array(jsonb_build_object(
            'topic', 'usage', 'change', 'updated', 'count', count(*))) as items
        from new_rows n where n.workspace_id is not null group by n.workspace_id
    ) c;
    return null;
end $$;
