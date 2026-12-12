-- online
-- A retry keeps the indexes a failed apply finished and rebuilds only one it left invalid.
select drop_invalid_index('tasks_logs_unpruned');
create index concurrently if not exists tasks_logs_unpruned on tasks (workspace_id, finished_at)
    where not logs_pruned and finished_at is not null;

select drop_invalid_index('container_logs_workspace');
create index concurrently if not exists container_logs_workspace on container_logs (workspace_id, logged_at)
    where workspace_id is not null;

select drop_invalid_index('container_logs_unowned');
create index concurrently if not exists container_logs_unowned on container_logs (logged_at)
    where workspace_id is null;

select drop_invalid_index('container_logs_workload');
create index concurrently if not exists container_logs_workload on container_logs (workload_id, writer, id)
    where workload_id is not null;

select drop_invalid_index('http_requests_workspace_started');
create index concurrently if not exists http_requests_workspace_started on http_requests (workspace_id, started_at);
