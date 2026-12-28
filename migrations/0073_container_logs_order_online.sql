-- online
select drop_invalid_index('container_logs_container_order');
create index concurrently if not exists container_logs_container_order on container_logs (container_id, writer, id);
