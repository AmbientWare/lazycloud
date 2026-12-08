create table database_node_reports (
    database_id uuid primary key references databases (id) on delete cascade,
    container_id uuid not null references containers (id) on delete cascade,
    sequence bigint not null,
    role text check (role in ('primary', 'standby')),
    peer_connected boolean not null,
    peer_sync boolean not null,
    lag_bytes bigint not null,
    streamed_from uuid references databases (id),
    reported_at timestamptz not null default now()
);

create index database_node_reports_container on database_node_reports (container_id);

alter table databases add column resize_to text;

-- Postgres checks a unique constraint that is not deferrable row by row, so
-- one statement could never exchange the workloads of two rows. A deferrable
-- one is checked when the statement ends.
alter table databases
    drop constraint databases_workload_id_key,
    add constraint databases_workload_id_key unique (workload_id) deferrable initially immediate;

create function host_silence_counts_at(heartbeat_seconds float8, serving_seconds float8) returns timestamptz
language sql stable parallel safe
return (select min(s.serving_since) + make_interval(secs => serving_seconds) from server_heartbeats s
        where s.seen_at > now() - make_interval(secs => heartbeat_seconds));
