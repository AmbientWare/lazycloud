-- online
-- Deleting an attempt looks for the task that names it.
select drop_invalid_index('tasks_current_attempt');
create index concurrently if not exists tasks_current_attempt on tasks (current_attempt_id)
    where current_attempt_id is not null;
