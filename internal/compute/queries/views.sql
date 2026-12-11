-- name: WorkspaceCompute :one
-- The connection a workspace lives in, if any, and how many of its workloads
-- are deployed and accepting work.
select cc.id as connection_id, cc.aws_account_id, cc.phase as connection_phase,
       (select count(*)
        from workloads wl join apps a on a.id = wl.app_id
        where a.workspace_id = w.id and wl.desired_state = 'active' and a.state = 'active'
          and wl.active_release_id is not null)::int as workload_count
from workspaces w
left join cloud_connections cc on cc.id = w.connection_id
where w.id = @workspace_id;

-- name: ComputeWorkloads :many
select wl.id, a.name as app, wl.name, wl.kind, r.spec
from workloads wl
join apps a on a.id = wl.app_id
join releases r on r.id = wl.active_release_id
where a.workspace_id = @workspace_id and wl.desired_state <> 'deleted' and a.state <> 'deleted'
  and (a.name, wl.name) > (@after_app::text, @after_name::text)
order by a.name, wl.name
limit @max_rows;

-- name: ConnectionInstances :many
-- The cloud hosts a connection's account is shown, newest first: live ones,
-- and those that ended in the last day other than launches refused for
-- capacity.
select h.id, h.region, h.availability_zone, h.instance_id, h.instance_type, h.market,
       h.phase, h.phase_message, h.phase_at, h.failure, h.state, h.last_seen_at, h.capacity_state,
       h.capacity_reason, h.gpu_type, h.gpu_count, h.cpu_millis, h.memory_bytes, h.launch_attempts,
       h.agent_version, h.launched_at, h.created_at, coalesce(h.hourly_micros, 0)::bigint as hourly_micros
from hosts h
where h.connection_id = @connection_id::uuid and h.kind = 'connection'
  and (h.phase not in ('deleted', 'failed') or h.phase_at > now() - interval '1 day')
  and h.failure is distinct from 'no_capacity'
  and h.id < @before_id
order by h.id desc
limit @max_rows;
