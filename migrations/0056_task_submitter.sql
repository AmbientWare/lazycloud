-- The user whose request admitted the task; null when no user did, as for a
-- cron occurrence or a task another task spawned.
alter table tasks add column submitted_by uuid references users (id) on delete set null;
