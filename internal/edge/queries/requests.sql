-- name: InsertRequests :exec
-- One batch of finished requests. A release deleted since is skipped, so
-- the rest of the batch is kept.
insert into http_requests (id, workspace_id, workload_id, release_id, container_id, method, path, status,
                           started_at, duration_ms, request_bytes, response_bytes)
select (@ids::uuid[])[i], (@workspace_ids::uuid[])[i], (@workload_ids::uuid[])[i], r.id,
       nullif((@container_ids::uuid[])[i], '00000000-0000-0000-0000-000000000000'::uuid),
       (@methods::text[])[i], (@paths::text[])[i], (@statuses::int[])[i], (@started_ats::timestamptz[])[i],
       (@durations::bigint[])[i], (@request_bytes::bigint[])[i], (@response_bytes::bigint[])[i]
from generate_subscripts(@ids::uuid[], 1) as i
join releases r on r.id = (@release_ids::uuid[])[i]
on conflict (id) do nothing;

-- name: InsertRequestCallbacks :one
-- A callback per written request whose release names a callback_url: a
-- client that left (499) cancelled it, a 5xx failed it. While max_pending of
-- a release's callbacks wait, the rest are recorded as failed with the
-- reason instead of queued, so a flood of requests cannot fill the queue
-- every workspace's callbacks share. Concurrent edges can each fill the cap
-- once. A batch written again adds none. Returns the queued and dropped
-- counts.
with batch as (
    select h.id, h.workspace_id, h.release_id, r.spec ->> 'callback_url' as url,
           case when h.status = 499 then 'cancelled' when h.status >= 500 then 'failed' else 'succeeded' end as event,
           row_number() over (partition by h.release_id order by h.id) as n
    from http_requests h
    join releases r on r.id = h.release_id
    where h.id = any(@ids::uuid[]) and r.spec ->> 'callback_url' is not null
), waiting as (
    select b.release_id, (
        select count(*) from task_callbacks p where p.release_id = b.release_id and p.state = 'pending'
    ) as pending
    from (select distinct release_id from batch) b
), inserted as (
    insert into task_callbacks (request_id, release_id, workspace_id, url, event, attempt, max_attempts, state,
                                finished_at, last_error)
    select b.id, b.release_id, b.workspace_id, b.url, b.event, 1, 1,
           case when w.pending + b.n <= @max_pending::bigint then 'pending' else 'failed' end,
           case when w.pending + b.n <= @max_pending::bigint then null else now() end,
           case when w.pending + b.n <= @max_pending::bigint then null
                else 'dropped: ' || @max_pending::bigint || ' callbacks of this release were already waiting' end
    from batch b
    join waiting w on w.release_id = b.release_id
    on conflict (request_id) do nothing
    returning state
)
select count(*) filter (where state = 'pending')::int as queued,
       count(*) filter (where state = 'failed')::int as dropped
from inserted;

-- name: PruneRequests :execrows
-- The workspaces' requests that ended longer ago than the retention, a
-- bounded batch at a time.
delete from http_requests where id in (
    select old.id from http_requests old
    where old.workspace_id = any(@workspace_ids::uuid[])
      and old.started_at < now() - make_interval(secs => @retention_seconds::float8)
      and old.started_at + make_interval(secs => old.duration_ms / 1000.0)
          < now() - make_interval(secs => @retention_seconds::float8)
    limit @max_rows
    for update skip locked
);

-- name: ListRequests :many
select h.id, a.name as app_name, w.name, w.kind, h.release_id, rel.version, h.container_id,
       h.method, h.path, h.status, h.started_at, h.duration_ms, h.request_bytes, h.response_bytes
from http_requests h
join workloads w on w.id = h.workload_id
join apps a on a.id = w.app_id
join releases rel on rel.id = h.release_id
where h.workspace_id = @workspace_id and a.name = @app_name and a.state <> 'deleted'
  and (sqlc.narg(name)::text is null or w.name = sqlc.narg(name))
  and (sqlc.narg(before)::uuid is null or h.id < sqlc.narg(before))
order by h.id desc
limit @max_rows;

-- name: GetRequest :one
select h.id, a.name as app_name, w.name, w.kind, h.release_id, rel.version, h.container_id,
       h.method, h.path, h.status, h.started_at, h.duration_ms, h.request_bytes, h.response_bytes
from http_requests h
join workloads w on w.id = h.workload_id
join apps a on a.id = w.app_id
join releases rel on rel.id = h.release_id
where h.id = @id and h.workspace_id = @workspace_id;
