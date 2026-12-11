-- A schedule ends with its function. Deleting an app or a function keeps
-- their rows for task history, so the cascade never removed these.
delete from schedules s
using workloads w, apps a
where w.id = s.workload_id and a.id = w.app_id
  and (w.desired_state = 'deleted' or a.state = 'deleted');

-- A task log line, a container output line and a request record expire when
-- the retention of their workspace's plan ends, stamped when written as an
-- artifact's is. Rows written before the stamp keep the longest window from
-- now: the default is evaluated once, so adding the column rewrites nothing.
alter table task_logs add column expires_at timestamptz not null default now() + interval '90 days';
alter table task_logs alter column expires_at drop default;
create index task_logs_expiry on task_logs (expires_at);

alter table container_logs add column expires_at timestamptz not null default now() + interval '90 days';
alter table container_logs alter column expires_at drop default;
create index container_logs_expiry on container_logs (expires_at);
drop index container_logs_logged;

-- A container output line carries its workload, as a task log line does, so
-- a workload's lines are read without walking its containers. A build
-- container has none.
alter table container_logs add column workload_id uuid;
update container_logs l set workload_id = c.workload_id from containers c where c.id = l.container_id;
create index container_logs_workload on container_logs (workload_id, id) where workload_id is not null;

alter table http_requests add column expires_at timestamptz not null default now() + interval '90 days';
alter table http_requests alter column expires_at drop default;
create index http_requests_expiry on http_requests (expires_at);

-- When storage first refused a starting container a disk another container
-- holds: the container is placed, has its image and waits only for the disk.
alter table containers add column disk_wait_at timestamptz;

-- A pod scaled to a count holds its serving containers: they stop when the
-- count changes, not when their timeout passes.
create function scale_holds(c containers) returns boolean
language sql stable parallel safe
return c.purpose = 'serve' and exists (
    select 1 from pod_states s where s.workload_id = c.workload_id and s.replicas is not null
);
