alter table hosts
    add column pod_address text,
    add column pod_certificate bytea check (octet_length(pod_certificate) <= 4096);

create function reaches_pods(c containers) returns boolean
language sql immutable parallel safe
return c.workload_id is not null and not c.block_network and c.allow_list = '{}';

create table pod_addresses (
    workspace_id uuid not null references workspaces (id) on delete cascade,
    index integer not null check (index between 1 and 131070),
    workload_id uuid not null unique references workloads (id) on delete cascade,
    primary key (workspace_id, index)
);
