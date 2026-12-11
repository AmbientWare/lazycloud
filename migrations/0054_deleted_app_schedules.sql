-- A schedule ends with its function. Deleting an app or a function keeps
-- their rows for task history, so the cascade never removed these.
delete from schedules s
using workloads w, apps a
where w.id = s.workload_id and a.id = w.app_id
  and (w.desired_state = 'deleted' or a.state = 'deleted');
