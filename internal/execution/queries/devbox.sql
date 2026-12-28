-- name: DevboxWorkload :one
select w.id, w.name, w.kind, w.desired_state, a.name as app_name, a.state as app_state, a.id as app_id,
       w.active_release_id, coalesce(r.spec, 'null')::jsonb as spec, coalesce(r.start_failures, 0)::int as start_failures,
       coalesce(gave_up(r, @start_failure_limit), false)::bool as gave_up,
       (select count(*) from workloads o join apps oa on oa.id = o.app_id
        where oa.workspace_id = a.workspace_id and o.kind = 'pod' and o.name = w.name
          and o.desired_state <> 'deleted' and oa.state <> 'deleted')::int as same_name
from workloads w
join apps a on a.id = w.app_id
left join releases r on r.id = w.active_release_id
where w.id = @id and a.workspace_id = @workspace_id and w.desired_state <> 'deleted';

-- name: DevboxContainer :one
select c.id, c.state, c.host_id, c.keep_warm_seconds, c.active_until, scale_holds(c) as held,
       coalesce(array(select st.stage from container_startup_stages st where st.container_id = c.id), '{}')::text[] as stages,
       (select count(*) from container_leases l where l.container_id = c.id and l.expires_at > now())::int as connections,
       coalesce((select max(l.expires_at) from container_leases l where l.container_id = c.id), c.created_at)::timestamptz
           as last_connection
from containers c
where c.workload_id = @workload_id::uuid and c.purpose = 'serve' and c.state <> 'stopped'
order by c.created_at desc, c.id desc
limit 1;

-- name: PodFailure :one
select c.id, coalesce(c.exit_message, c.stop_reason)::text as reason
from containers c
where c.workload_id = @workload_id::uuid and c.purpose = 'serve' and c.state = 'stopped'
  and c.stop_reason in ('start_failed', 'crashed', 'out_of_memory', 'load_error', 'exited')
  and (sqlc.narg(since)::timestamptz is null or c.stopped_at > sqlc.narg(since))
order by c.stopped_at desc
limit 1;
