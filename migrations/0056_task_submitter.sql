-- The user whose request admitted the task or, for a task another task
-- spawned, the root of its call graph; null when no user did, as for a cron
-- occurrence.
alter table tasks add column submitted_by uuid references users (id) on delete set null;
