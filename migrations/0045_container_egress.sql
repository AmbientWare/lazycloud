-- The last internet egress count a container's host reported, per counter.
-- A host starts a new counter, with a later id, whenever its count starts
-- again from zero; added is what the row's last advance put in
-- egress_quarters.
create table container_egress_counters (
    container_id uuid primary key references containers (id) on delete cascade,
    counter_id uuid not null,
    bytes bigint not null check (bytes >= 0),
    added bigint not null check (added >= 0)
);
