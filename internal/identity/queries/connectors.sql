-- name: InsertConnectorCode :exec
insert into connector_codes (code_hash, user_id, workspace_ids, client_name, client_hash, redirect_uri, code_challenge, expires_at)
values (@code_hash, @user_id, @workspace_ids, @client_name, @client_hash, @redirect_uri, @code_challenge, @expires_at);

-- name: TakeConnectorCode :one
delete from connector_codes where code_hash = @code_hash
returning user_id, workspace_ids, client_name, client_hash, redirect_uri, code_challenge, (expires_at > now())::bool as live;

-- name: InsertConnector :one
insert into connectors (user_id, client_name, client_hash, refresh_hash)
values (@user_id, @client_name, @client_hash, @refresh_hash)
returning id;

-- name: InsertConnectorWorkspaces :exec
insert into connector_workspaces (connector_id, workspace_id)
select @connector_id, w.id from workspaces w where w.id = any(@workspace_ids::uuid[]);

-- name: RotateConnector :one
-- The row lock makes two refreshes with one token serial; the second finds
-- no row.
with rotated as (
    update connectors set refresh_hash = @next_hash::bytea, refreshed_at = now()
    where connectors.refresh_hash = @refresh_hash::bytea and connectors.client_hash = @client_hash::bytea
    returning id, user_id, client_name
), retired as (
    insert into connector_retired_tokens (refresh_hash, connector_id)
    select @refresh_hash::bytea, r.id from rotated r
), ended as (
    delete from api_tokens t using rotated r where t.connector_id = r.id
)
select id, user_id, client_name from rotated;

-- name: DeleteReplayedConnector :execrows
delete from connectors c
using connector_retired_tokens r
where r.refresh_hash = @refresh_hash and c.id = r.connector_id and c.client_hash = @client_hash;

-- name: PruneRetiredConnectorTokens :execrows
delete from connector_retired_tokens
where refresh_hash in (
    select p.refresh_hash from connector_retired_tokens p
    where p.retired_at < now() - make_interval(secs => @age_seconds::float8)
    order by p.retired_at limit @row_limit
);

-- name: ListConnectors :many
select c.id, c.client_name, c.created_at, c.refreshed_at,
    array(
        select w.name from connector_workspaces cw join workspaces w on w.id = cw.workspace_id
        where cw.connector_id = c.id order by w.name
    )::text[] as workspace_names
from connectors c
where c.user_id = @user_id
  and (sqlc.narg(before)::uuid is null or c.id < sqlc.narg(before)::uuid)
order by c.id desc
limit @row_limit;

-- name: DeleteConnector :execrows
delete from connectors where id = @id and user_id = @user_id;

-- name: PruneConnectorCodes :execrows
delete from connector_codes
where code_hash in (
    select p.code_hash from connector_codes p where p.expires_at < now()
    order by p.expires_at limit @row_limit
);

-- name: PruneConnectors :execrows
delete from connectors
where id in (
    select p.id from connectors p where p.refreshed_at < now() - make_interval(secs => @idle_seconds::float8)
    order by p.refreshed_at limit @row_limit
);
