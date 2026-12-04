create table app_sessions (
    id uuid primary key default uuidv7(),
    session_id uuid not null references sessions (id) on delete cascade,
    host text not null,
    code_hash bytea unique,
    token_hash bytea unique,
    expires_at timestamptz not null,
    check ((code_hash is null) <> (token_hash is null))
);

create index app_sessions_session on app_sessions (session_id);
create index app_sessions_expiry on app_sessions (expires_at);
