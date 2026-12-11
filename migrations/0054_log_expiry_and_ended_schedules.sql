-- A schedule ends with its function. Deleting an app or a function keeps
-- their rows for task history, so the cascade never removed these.
delete from schedules s
using workloads w, apps a
where w.id = s.workload_id and a.id = w.app_id
  and (w.desired_state = 'deleted' or a.state = 'deleted');

-- Logs and request records are kept for the retention of their workspace's
-- plan, read when they are pruned. Every column here is nullable or has a
-- constant default, so no table is rewritten and a server of the previous
-- release, which names none of them, keeps writing. 0060 builds the indexes.

-- A task's lines go together once the task ended longer ago than the
-- retention. logs_pruned marks a task whose lines are gone, so pruning
-- visits each ended task once.
alter table tasks add column logs_pruned boolean not null default false;

-- A container output line carries its workspace, whose plan decides how
-- long it is kept, and its workload, so a workload's lines are read without
-- walking its containers. writer orders the lines of a workload's
-- containers as a task log line's does. Lines without a workspace were
-- written before it was recorded and are kept seven days.
alter table container_logs add column workspace_id uuid;
alter table container_logs add column workload_id uuid;
alter table container_logs add column writer xid8;
alter table container_logs alter column writer set default pg_current_xact_id();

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
