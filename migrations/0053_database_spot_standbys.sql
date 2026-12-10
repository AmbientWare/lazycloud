-- A pool host is bought on demand or on Spot; a stopped or hibernated
-- reserve is never one.
alter table hosts
    drop constraint hosts_database_pool_check,
    add constraint hosts_database_pool_check
        check (not database_pool or (kind in ('platform', 'connection') and market is not null and reserve_mode is null));

-- spot is whether the node may run on a Spot pool host: a standby may,
-- except while its primary runs on one, when the standby is the on-demand
-- node the primary hands over to.
create or replace view database_places as
select d.id as database_id,
       coalesce(v.region, d.place_region) as region,
       v.zone,
       (case when v.zone is null then d.avoid_zone end) as avoid_zone,
       (root.primary_id <> d.id and not exists (
           select 1
           from databases p
           join containers c on c.workload_id = p.workload_id and c.state in ('starting', 'ready', 'draining')
           join hosts h on h.id = c.host_id and h.market = 'spot'
           where p.id = root.primary_id))::boolean as spot
from databases d
join databases root on root.id = coalesce(d.replica_of, d.id)
left join block_volumes v on v.id = d.block_volume_id;
