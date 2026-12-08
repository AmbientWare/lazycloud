-- name: ContainerNode :one
select d.id, d.name, d.engine
from containers c
join databases d on d.workload_id = c.workload_id and d.deleted_at is null
where c.id = @container_id and c.host_id = @host_id and c.state <> 'stopped';
