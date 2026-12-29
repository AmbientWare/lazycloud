-- online
select drop_invalid_index('containers_workload_stopped');
create index concurrently if not exists containers_workload_stopped on containers (workload_id, stopped_at) where state = 'stopped';
