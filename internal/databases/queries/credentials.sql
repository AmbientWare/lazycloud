-- name: DatabaseCredentials :many
select id, name, access, is_default, password, verifier, version, created_at, rotated_at
from database_credentials
where database_id = @database_id
order by name;

-- name: CredentialPage :many
select id, name, access, is_default, password, verifier, version, created_at, rotated_at
from database_credentials
where database_id = @database_id and name > @after_name
order by name
limit @max_rows;

-- name: CredentialNamed :one
select id, name, access, is_default, password, verifier, version, created_at, rotated_at
from database_credentials
where database_id = @database_id and name = @name;

-- name: InsertCredential :exec
insert into database_credentials (id, database_id, name, access, is_default, password, verifier, version)
values (@id, @database_id, @name, @access, @is_default, @password, @verifier, @version);

-- name: RotateCredential :exec
update database_credentials set password = @password, verifier = @verifier, version = @version, rotated_at = now()
where id = @id;

-- name: DeleteCredential :exec
delete from database_credentials where id = @id;

-- name: DeleteCredentials :exec
delete from database_credentials where database_id = @database_id;

-- name: CountCredentials :one
select count(*)::int from database_credentials where database_id = @database_id;

-- name: NextCredentialsVersion :one
update databases set credentials_version = credentials_version + 1
where id = @id and replica_of is null
returning credentials_version;

-- name: SetEnginePassword :exec
update databases set engine_password = @engine_password where id = @id and replica_of is null;

-- name: EnginePassword :one
select engine_password from databases where id = @id and replica_of is null;

-- name: CredentialDatabase :one
select d.id, d.name, d.engine, d.replicas,
       exists (select 1 from pod_addresses a
               where a.workspace_id = d.workspace_id and a.alias = d.name and a.public_id is not null)::bool as public,
       exists (select 1 from pod_addresses a
               where a.workspace_id = d.workspace_id and a.alias = d.name || @read_alias_suffix::text
                 and a.public_id is not null)::bool as public_read
from databases d
where d.workspace_id = @workspace_id and d.id = @id and d.deleted_at is null and d.replica_of is null;

-- name: PublicID :one
select public_id from pod_addresses where workspace_id = @workspace_id and alias = @alias::text;

-- name: CredentialReports :many
-- The reports of the nodes whose containers serve now; a node that serves
-- and has not reported yet has applied nothing.
select (n.id = root.primary_id)::bool as is_primary,
       coalesce(rep.credentials_applied, 0)::bigint as credentials_applied,
       coalesce(rep.credentials_failed, '{}')::text[] as credentials_failed
from databases root
join databases n on coalesce(n.replica_of, n.id) = root.id and n.deleted_at is null
join lateral (
    select c.id from containers c
    where c.workload_id = n.workload_id and c.state in ('starting', 'ready')
    order by c.id desc limit 1
) serving on true
left join database_node_reports rep on rep.database_id = n.id and rep.container_id = serving.id
where root.id = @id;

-- name: DatabasesWithoutCredentials :many
-- Only those whose every host runs an agent that gives a node its
-- credentials: a host still to open its first session waits for it.
select d.id, d.workspace_id
from databases d
where d.replica_of is null and d.deleted_at is null and d.id > @after
  and not exists (select 1 from database_credentials c where c.database_id = d.id and c.is_default)
  and not exists (select 1 from hosts h join databases n on n.id = h.database_id
                  where coalesce(n.replica_of, n.id) = d.id and h.state <> 'retired'
                    and not @feature::text = any(h.agent_features))
order by d.id
limit @max_rows;
