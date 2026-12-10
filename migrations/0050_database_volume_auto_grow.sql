alter table databases
    add column volume_auto_grow_limit_gib integer check (volume_auto_grow_limit_gib > 0),
    add column volume_grown_at timestamptz;

alter table database_node_reports
    add column volume_used_bytes bigint not null default 0,
    add column volume_total_bytes bigint not null default 0;
