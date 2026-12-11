-- name: LockSignInSubject :exec
-- Serializes first sign-ins of one WorkOS user, so it gets one account.
select pg_advisory_xact_lock(hashtextextended('workos-user:' || @workos_user_id::text, 0));

-- name: UserByWorkOSID :one
select id, status from users where workos_user_id = @workos_user_id::text for update;

-- name: UnlinkedUserByEmail :one
select id, status from users where lower(email) = lower(@email::text) and workos_user_id is null for update;

-- name: InsertSignedInUser :one
-- The account takes the email unless another account already holds it.
insert into users (email, display_name, avatar_url, workos_user_id)
select case when exists (select 1 from users o where lower(o.email) = lower(sqlc.narg(email)::text)) then null
            else sqlc.narg(email)::text end,
       coalesce(sqlc.narg(display_name)::text, ''), coalesce(sqlc.narg(avatar_url)::text, ''), @workos_user_id::text
returning id;

-- name: UpdateSignInProfile :exec
update users u
set display_name = coalesce(sqlc.narg(display_name)::text, u.display_name),
    avatar_url = coalesce(sqlc.narg(avatar_url)::text, u.avatar_url),
    workos_user_id = @workos_user_id::text,
    email = case
        when sqlc.narg(email)::text is null then u.email
        when exists (select 1 from users o where lower(o.email) = lower(sqlc.narg(email)::text) and o.id <> u.id) then u.email
        else sqlc.narg(email)::text
    end,
    updated_at = now()
where u.id = @id;

-- name: OwnedWorkspace :one
-- A workspace still being deleted is not one its owner can use.
select w.id, w.name
from workspace_members m
join workspaces w on w.id = m.workspace_id
where m.user_id = @user_id and m.role = 'owner' and w.state = 'active'
order by m.created_at
limit 1;

-- name: TakenWorkspaceNames :many
select name from workspaces where name = any(@names::text[]);

-- name: UserProfile :one
select id, email, display_name, avatar_url, is_admin, status, created_at
from users where id = @id;

-- name: WorkOSUserID :one
select workos_user_id from users where id = @id;

-- name: InsertSession :one
-- A session and the record of its sign-in, which outlasts it.
with signed_in as (insert into sign_ins (user_id) values (@user_id))
insert into sessions (user_id, token_hash, expires_at, workos_session_id)
values (@user_id, @token_hash, @expires_at, @workos_session_id)
returning id;

-- name: AuthenticateSession :one
-- A live session's user. A session expiring within renew_within renews to
-- expire idle after now, at most max_age after it began.
with renewed as (
    update sessions s
    set expires_at = least(now() + make_interval(secs => @idle_seconds::float8),
                           s.created_at + make_interval(secs => @max_age_seconds::float8))
    where s.token_hash = @token_hash and s.expires_at > now()
      and s.expires_at <= now() + make_interval(secs => @renew_within_seconds::float8)
)
select s.id, s.user_id, u.email, u.is_admin
from sessions s
join users u on u.id = s.user_id
where s.token_hash = @token_hash and s.expires_at > now() and u.status = 'active';

-- name: DeleteSession :one
delete from sessions where id = @id returning workos_session_id;

-- name: PruneSessions :execrows
delete from sessions
where id in (select p.id from sessions p where p.expires_at < now() order by p.expires_at limit @row_limit);

-- name: InsertAppSession :exec
insert into app_sessions (session_id, host, code_hash, expires_at)
values (@session_id, @host, @code_hash, @expires_at);

-- name: RedeemAppSession :execrows
update app_sessions
set token_hash = @token_hash, code_hash = null, expires_at = @expires_at
where code_hash = @code_hash and host = @host and expires_at > now();

-- name: AuthenticateAppSession :one
select s.user_id, u.email, u.is_admin
from app_sessions a
join sessions s on s.id = a.session_id
join users u on u.id = s.user_id
where a.token_hash = @token_hash and a.host = @host and a.expires_at > now()
  and s.expires_at > now() and u.status = 'active';

-- name: PruneAppSessions :execrows
delete from app_sessions
where id in (select p.id from app_sessions p where p.expires_at < now() order by p.expires_at limit @row_limit);
