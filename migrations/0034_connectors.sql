create table connectors (
    id uuid primary key default uuidv7(),
    user_id uuid not null references users (id) on delete cascade,
    client_name text not null,
    client_hash bytea not null,
    refresh_hash bytea not null unique,
    created_at timestamptz not null default now(),
    refreshed_at timestamptz not null default now()
);

create index connectors_user on connectors (user_id, id);

create table connector_retired_tokens (
    refresh_hash bytea primary key,
    connector_id uuid not null references connectors (id) on delete cascade,
    retired_at timestamptz not null default now()
);

create index connector_retired_tokens_age on connector_retired_tokens (retired_at);

create table connector_workspaces (
    connector_id uuid not null references connectors (id) on delete cascade,
    workspace_id uuid not null references workspaces (id) on delete cascade,
    primary key (connector_id, workspace_id)
);

create index connector_workspaces_workspace on connector_workspaces (workspace_id);

create table connector_codes (
    code_hash bytea primary key,
    user_id uuid not null references users (id) on delete cascade,
    workspace_ids uuid[] not null,
    client_name text not null,
    client_hash bytea not null,
    redirect_uri text not null,
    code_challenge text not null,
    expires_at timestamptz not null
);

create index connector_codes_expiry on connector_codes (expires_at);

alter table api_tokens add column connector_id uuid references connectors (id) on delete cascade;

create index api_tokens_connector on api_tokens (connector_id) where connector_id is not null;
