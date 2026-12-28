-- name: InsertSecret :one
insert into secrets (workspace_id, name, key_id, wrapped_key, nonce, ciphertext)
values (@workspace_id, @name, @key_id, @wrapped_key, @nonce, @ciphertext)
on conflict (workspace_id, name) do nothing
returning name, created_at, updated_at;

-- name: UpsertSecret :one
insert into secrets (workspace_id, name, key_id, wrapped_key, nonce, ciphertext)
values (@workspace_id, @name, @key_id, @wrapped_key, @nonce, @ciphertext)
on conflict (workspace_id, name) do update
set key_id = excluded.key_id,
    wrapped_key = excluded.wrapped_key,
    nonce = excluded.nonce,
    ciphertext = excluded.ciphertext,
    updated_at = now()
returning name, created_at, updated_at;

-- name: UpdateSecret :one
update secrets
set key_id = @key_id, wrapped_key = @wrapped_key, nonce = @nonce, ciphertext = @ciphertext, updated_at = now()
where workspace_id = @workspace_id and name = @name
returning name, created_at, updated_at;

-- name: SecretMetadata :one
select name, created_at, updated_at from secrets where workspace_id = @workspace_id and name = @name;

-- name: SealedSecrets :many
select name, key_id, wrapped_key, nonce, ciphertext, created_at, updated_at
from secrets
where workspace_id = @workspace_id and name = any(@names::text[]);

-- name: ListUserSecrets :many
select name, created_at, updated_at
from secrets
where workspace_id = @workspace_id and name > @after and not starts_with(name, @database_prefix::text)
order by name
limit @max_rows;

-- name: DeleteSecret :execrows
delete from secrets where workspace_id = @workspace_id and name = @name;

-- name: SecretUsers :many
select s.name::text as secret, a.name as app, w.kind, w.name as workload, r.id as release_id
from apps a
join workloads w on w.app_id = a.id
join releases r on r.id = w.active_release_id
cross join lateral (
    select jsonb_array_elements_text(coalesce(r.spec -> 'secrets', '[]'::jsonb))
    union
    select key.name
    from jsonb_array_elements(coalesce(r.spec -> 'volumes', '[]'::jsonb)) as v(spec)
    cross join lateral (values (v.spec -> 'cloud_bucket' ->> 'access_key_secret'),
                               (v.spec -> 'cloud_bucket' ->> 'secret_key_secret')) as key(name)
) as s(name)
where a.workspace_id = @workspace_id and a.state <> 'deleted' and not a.system and w.desired_state = 'active'
  and s.name = any(@names::text[])
order by a.name, w.kind, w.name;

-- name: SecretsChangedAt :one
select updated_at from secrets
where workspace_id = @workspace_id and name = any(@names::text[]) and not starts_with(name, @database_prefix::text)
order by updated_at desc
limit 1;

-- name: MissingSecrets :many
-- The names the workspace holds no secret by.
select n.name::text
from unnest(@names::text[]) as n(name)
where not exists (select 1 from secrets s where s.workspace_id = @workspace_id and s.name = n.name)
order by n.name;
