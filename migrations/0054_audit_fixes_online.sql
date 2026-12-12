-- online
-- The indexes over the log expiry columns 0053 added.

-- Ended tasks whose log lines are still stored, for the prune of a
-- workspace's tasks that ended before its retention.
drop index concurrently if exists tasks_logs_unpruned;
create index concurrently tasks_logs_unpruned on tasks (workspace_id, finished_at)
    where not logs_pruned and finished_at is not null;

drop index concurrently if exists container_logs_workspace;
create index concurrently container_logs_workspace on container_logs (workspace_id, logged_at)
    where workspace_id is not null;

-- Lines from before a line carried its workspace. container_logs_logged
-- stays for the previous release's prune while both releases run.
drop index concurrently if exists container_logs_unowned;
create index concurrently container_logs_unowned on container_logs (logged_at)
    where workspace_id is null;

drop index concurrently if exists container_logs_workload;
create index concurrently container_logs_workload on container_logs (workload_id, writer, id)
    where workload_id is not null;

drop index concurrently if exists http_requests_workspace_started;
create index concurrently http_requests_workspace_started on http_requests (workspace_id, started_at);
