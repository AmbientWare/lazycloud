-- name: ContainerAuthority :one
select c.state, c.workspace_id, w.name as workspace_name, w.state as workspace_state,
       in_system_app(c) as system,
       array(select jsonb_array_elements_text(coalesce(r.spec -> 'secrets', '[]')))::text[] as secrets
from containers c
join workspaces w on w.id = c.workspace_id
left join releases r on r.id = c.release_id
where c.id = @id and c.host_id = @host_id;

-- name: RunningTaskOnContainer :one
select a.id as attempt_id, coalesce(t.root_task_id, t.id)::uuid as root_task_id
from tasks t
join attempts a on a.id = t.current_attempt_id
where t.id = @task_id and t.status = 'running' and a.container_id = @container_id and a.state = 'running';

-- name: LockStartingContainer :one
select state from containers where id = @id and host_id = @host_id for update;

-- name: EnqueueCallbacks :execrows
insert into task_callbacks (task_id, workspace_id, url, event, attempt, max_attempts, failure)
select t.id, t.workspace_id, r.spec ->> 'callback_url', @event, t.attempt_count, t.max_attempts, v.failure
from (select unnest(@task_ids::uuid[]) as task_id, unnest(@failures::jsonb[]) as failure) v
join tasks t on t.id = v.task_id
join releases r on r.id = t.release_id
where r.spec ->> 'callback_url' is not null
on conflict (task_id, event, attempt) do nothing;

-- name: EnqueueTaskWebhooks :exec
select lc_webhook_event(t.workspace_id, a.name, @event::text, jsonb_build_object(
    'task_id', t.id, 'root_task_id', coalesce(t.root_task_id, t.id), 'status', t.status,
    'app', a.name, 'workload', jsonb_build_object('kind', w.kind, 'name', w.name, 'version', r.version),
    'attempt_number', t.attempt_count, 'max_attempts', t.max_attempts,
    'error', t.failure,
    'finished_at', finished.go_rfc3339_nano_utc))
from tasks t
cross join lateral (
    select rtrim(rtrim(to_char(t.finished_at at time zone 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'), '0'), '.') || 'Z' as go_rfc3339_nano_utc
) finished
join releases r on r.id = t.release_id
join workloads w on w.id = t.workload_id
join apps a on a.id = w.app_id
where t.id = any(@task_ids::uuid[])
  and exists (select 1 from webhooks h where h.workspace_id = t.workspace_id and h.enabled);

-- name: EnqueueWorkloadFailedWebhook :exec
select lc_webhook_event(a.workspace_id, a.name, 'workload.failed', jsonb_build_object(
    'app', a.name, 'workload', jsonb_build_object('kind', w.kind, 'name', w.name, 'version', r.version),
    'reason', @reason::text, 'message', @message::text))
from releases r
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where r.id = @release_id and not a.system;
