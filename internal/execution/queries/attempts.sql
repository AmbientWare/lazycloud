-- name: LockTasksForAttempts :many
select a.id as attempt_id, t.id, t.status, t.attempt_count, t.max_attempts, t.preemptions,
       t.release_id, t.current_attempt_id
from attempts a
join tasks t on t.id = a.task_id
where a.id = any(@attempt_ids::uuid[])
order by t.id
for update of t;

-- name: LockRunningAttempts :many
select a.id, a.container_id, c.host_id, c.state as container_state
from attempts a
join containers c on c.id = a.container_id
where a.id = any(@ids::uuid[]) and a.state = 'running'
order by a.id
for update of a;

-- name: SetAttemptStates :exec
update attempts a
set state = v.state, preempted = v.preempted, finished_at = now()
from (select unnest(@ids::uuid[]) as id, unnest(@states::text[]) as state, unnest(@preempted::bool[]) as preempted) v
where a.id = v.id;

-- name: DeleteAttempts :exec
delete from attempts where id = any(@ids::uuid[]);

-- name: UnclaimTasks :exec
update tasks t
set status = 'queued', current_attempt_id = null, attempt_count = t.attempt_count - 1,
    started_at = case when t.attempt_count > 1 then t.started_at end
where t.id = any(@ids::uuid[]);

-- name: ReleaseSpecs :many
select id, spec from releases where id = any(@ids::uuid[]);

-- name: SucceedTasks :exec
update tasks set status = 'succeeded', finished_at = now() where id = any(@ids::uuid[]);

-- name: InsertTaskResults :exec
insert into task_results (task_id, data)
select unnest(@task_ids::uuid[]), unnest(@data::bytea[]);

-- name: RequeueTasks :exec
update tasks t
set status = 'queued',
    current_attempt_id = null,
    available_at = now() + make_interval(secs => v.delay_seconds),
    max_attempts = t.max_attempts + v.uncharged::int,
    preemptions = t.preemptions + v.preempted::int
from (select unnest(@ids::uuid[]) as id, unnest(@delay_seconds::float8[]) as delay_seconds,
             unnest(@uncharged::bool[]) as uncharged, unnest(@preempted::bool[]) as preempted) v
where t.id = v.id;

-- name: FailRunningTasks :exec
update tasks t
set status = 'failed', failure = v.failure, finished_at = now(),
    preemptions = t.preemptions + v.preempted::int
from (select unnest(@ids::uuid[]) as id, unnest(@failures::jsonb[]) as failure,
             unnest(@preempted::bool[]) as preempted) v
where t.id = v.id;
