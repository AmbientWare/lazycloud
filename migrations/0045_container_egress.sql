create table container_egress_counters (
    container_id uuid primary key references containers (id) on delete cascade,
    counter_id uuid not null,
    bytes bigint not null check (bytes >= 0),
    added bigint not null check (added >= 0)
);
