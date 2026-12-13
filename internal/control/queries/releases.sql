-- name: ReleaseByDigest :one
select r.id, r.version, r.created_at
from releases r
where r.workload_id = @workload_id and r.spec_digest = @spec_digest
  and (not @unversioned_only::bool or r.version is null)
  and not is_preview(r)
order by (r.id = sqlc.narg(active_release_id)::uuid) desc nulls last, r.id desc
limit 1;
