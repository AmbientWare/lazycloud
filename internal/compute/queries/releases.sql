-- name: TargetRelease :one
select version, sha256_amd64, sha256_arm64, rollout_percent, build from agent_releases where target;

-- name: AgentRelease :one
select version, sha256_amd64, sha256_arm64, rollout_percent, build from agent_releases where version = @version;

-- name: UpsertAgentRelease :execrows
insert into agent_releases (version, sha256_amd64, sha256_arm64, rollout_percent, build)
values (@version, sqlc.narg(sha256_amd64), sqlc.narg(sha256_arm64), @rollout_percent, sqlc.narg(build))
on conflict (version) do update
set rollout_percent = excluded.rollout_percent
where agent_releases.sha256_amd64 is not distinct from excluded.sha256_amd64
  and agent_releases.sha256_arm64 is not distinct from excluded.sha256_arm64;

-- name: ClearTargetRelease :exec
update agent_releases set target = false where target and version <> @version;

-- name: SetTargetRelease :execrows
update agent_releases set target = true where version = @version;

-- name: OfferAgentUpdate :one
-- A joining host gets its own window and is offered the update again as soon
-- as that passes; any other waits out the retry after its window.
update hosts h
set updating_until = now() + make_interval(secs => case when h.phase = 'joining' then @join_window_seconds::float8 else @window_seconds::float8 end)
from agent_updates u
where h.id = @id and u.host_id = h.id
  and (h.updating_until is null
       or h.updating_until < now() - make_interval(secs => case when h.phase = 'joining' then 0 else @retry_seconds::float8 end))
returning u.version, u.architecture, u.sha256;
