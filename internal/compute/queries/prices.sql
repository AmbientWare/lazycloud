-- name: UpsertSpotPrices :exec
insert into spot_prices (region, availability_zone_id, instance_type, hourly_micros, effective_at, observed_at)
select @region::text, unnest(@zone_ids::text[]), unnest(@instance_types::text[]), unnest(@hourly_micros::bigint[]),
       unnest(@effective_at::timestamptz[]), now()
on conflict (region, availability_zone_id, instance_type) do update
set hourly_micros = excluded.hourly_micros, effective_at = excluded.effective_at, observed_at = excluded.observed_at;

-- name: ScoreSpotPools :exec
-- A zone id names one zone in one region.
update spot_prices s
set placement_score = v.score, scored_at = now()
from (select unnest(@zone_ids::text[]) as zone_id, unnest(@instance_types::text[]) as instance_type,
             unnest(@scores::smallint[]) as score) v
where s.availability_zone_id = v.zone_id and s.instance_type = v.instance_type;

-- name: FreshSpotPrices :many
select region, availability_zone_id, instance_type, hourly_micros, effective_at, observed_at,
       coalesce(case when scored_at > now() - make_interval(secs => @score_age_seconds::float8) then placement_score end,
                0)::smallint as placement_score
from spot_prices
where observed_at > now() - make_interval(secs => @max_age_seconds::float8)
order by region, availability_zone_id, instance_type;

-- name: SpotPricesStale :one
select (exists (select 1 from spot_prices)
        and not exists (select 1 from spot_prices where observed_at > now() - make_interval(secs => @max_age_seconds::float8)))::bool;

-- name: PoolScore :one
select coalesce(max(placement_score) filter (where scored_at > now() - make_interval(secs => @fresh_seconds::float8)), 0)::int
from spot_prices
where availability_zone_id = @zone_id and instance_type = @instance_type;
