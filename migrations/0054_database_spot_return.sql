-- spot_host_id is the serving Spot pool host compute holds room on for a
-- database node that may run on Spot and runs on demand.
alter table containers add column spot_host_id uuid references hosts (id) on delete set null;

-- spot is whether the node may run on a Spot pool host: a standby may,
-- except while its primary runs on one, when the standby is the on-demand
-- node the primary hands over to, and except while a resize has yet to
-- reach its primary, when the standby is the node the resize promotes.
create or replace view database_places as
select d.id as database_id,
       coalesce(v.region, d.place_region) as region,
       v.zone,
       (case when v.zone is null then d.avoid_zone end) as avoid_zone,
       (root.primary_id <> d.id
        and not exists (
            select 1
            from databases p
            join containers c on c.workload_id = p.workload_id and c.state in ('starting', 'ready', 'draining')
            join hosts h on h.id = c.host_id and h.market = 'spot'
            where p.id = root.primary_id)
        and not (root.resize_to is not null and exists (
            select 1
            from databases p
            join workloads w on w.id = p.workload_id
            join releases r on r.id = w.active_release_id
            where p.id = root.primary_id
              and r.spec -> 'pod' -> 'database' ->> 'size' is distinct from root.resize_to)))::boolean as spot
from databases d
join databases root on root.id = coalesce(d.replica_of, d.id)
left join block_volumes v on v.id = d.block_volume_id;
