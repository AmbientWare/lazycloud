lock table task_logs, container_logs in access exclusive mode;
create sequence log_line_ids as bigint;
select setval('log_line_ids', greatest((select max(id) from task_logs), (select max(id) from container_logs), 0) + 1, false);
alter table task_logs alter column id drop identity;
alter table task_logs alter column id set default nextval('log_line_ids');
alter table container_logs alter column id drop identity;
alter table container_logs alter column id set default nextval('log_line_ids');
