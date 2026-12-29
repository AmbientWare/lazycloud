-- name: RegisterEdge :exec
insert into edges (id, relay_address, token_sha256, expires_at)
values (@id, @relay_address, @token_sha256, @expires_at)
on conflict (id) do update set relay_address = excluded.relay_address, expires_at = excluded.expires_at;

-- name: ForgetEdge :exec
delete from edges where id = @id;

-- name: ForgetExpiredEdges :exec
-- Their host links go with them.
delete from edges where expires_at < now();

-- name: EdgeToken :one
select token_sha256, expires_at from edges where id = @id and expires_at > now();

-- name: UnlinkHost :exec
-- Only this edge's link: the agent may have reconnected to another.
delete from host_data_links where host_id = @host_id and edge_id = @edge_id;

-- name: HostEdge :one
select e.id, e.relay_address, l.admits
from host_data_links l
join edges e on e.id = l.edge_id
where l.host_id = @host_id and e.expires_at > now();

-- name: LinkHost :exec
-- Records that the host's newest Listen call is at this edge.
insert into host_data_links (host_id, edge_id, admits)
select id, @edge_id, @admits from hosts where id = @host_id
on conflict (host_id) do update set edge_id = excluded.edge_id, admits = excluded.admits, updated_at = now();

-- name: RestateHostLinks :exec
-- Brings back links lost with an expired registration. A host whose link is
-- at another live edge has its newest Listen there.
insert into host_data_links (host_id, edge_id, admits)
select h.id, @edge_id, l.admits
from (select unnest(@host_ids::uuid[]) as host_id, unnest(@admits::boolean[]) as admits) l
join hosts h on h.id = l.host_id
on conflict (host_id) do update set edge_id = excluded.edge_id, admits = excluded.admits, updated_at = now()
where host_data_links.edge_id = excluded.edge_id
   or not exists (select from edges e where e.id = host_data_links.edge_id and e.expires_at > now());
