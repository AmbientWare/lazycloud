-- name: ReserveSessionHost :one
select h.phase, h.phase_at, h.reserve_mode, h.gpu_count,
       coalesce(h.updating_until > now(),
                exists (select 1 from agent_updates u where u.host_id = h.id))::bool as updating
from hosts h where h.id = @id;

-- name: ReserveProofHost :one
select id, phase, phase_at, boot_id, gpu_count, preflight, on_target(rollout_bucket, @agent_version::text)::bool as current
from hosts where id = @id for update;

-- name: LiveHostContainers :one
select count(*) from containers where host_id = @id and state <> 'stopped';

-- name: AcceptReserveStop :execrows
update hosts
set phase = 'stopping', phase_message = @message, phase_at = now(),
    sleep_attempt_id = @sleep_attempt_id, sleep_boot_id = @sleep_boot_id,
    prepared_agent_version = @prepared_agent_version, gpu_proven = @gpu_proven, updated_at = now()
where id = @id and phase = 'preparing' and phase_at = @phase_at;

-- name: ResumeHost :one
select phase, reserve_mode, sleep_attempt_id, sleep_boot_id from hosts where id = @id for update;

-- name: HostsEnteringService :many
-- One host or all of them: joining with an open session and not bought for
-- the reserve. enters is whether it takes work now: its agent runs the
-- release it should, or it has been joining for longer than the limit.
select h.id,
       (not exists (select 1 from agent_updates u where u.host_id = h.id)
        or h.phase_at < now() - make_interval(secs => @limit_seconds::float8))::bool as enters
from hosts h
where h.phase = 'joining' and h.state = 'online' and h.reserve_mode is null
  and (sqlc.narg(id)::uuid is null or h.id = sqlc.narg(id))
order by h.id
for update of h;

-- name: SayHostUpdates :exec
update hosts set phase_message = @message, updated_at = now()
where id = @id and phase = 'joining' and phase_message <> @message;

-- name: RecordResumeOutcome :exec
update hosts
set last_resume_outcome = @outcome,
    image_evidence = case
        when @outcome = 'memory_restored' then 'saved'
        when @outcome = 'cold_boot' and image_evidence = 'saved' then 'failed'
        else image_evidence
    end,
    sleep_attempt_id = null, sleep_boot_id = null, updated_at = now()
where id = @id;

-- name: EndLastStop :exec
update hosts
set stop_requested_at = null, force_stop_at = null, hibernate_refused_at = null, stopped_at = null, updated_at = now()
where id = @id;
