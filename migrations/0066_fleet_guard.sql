create table fleet_guard (
    singleton boolean primary key default true check (singleton),
    enabled boolean not null default false,
    limit_micros bigint check (limit_micros > 0),
    start_minute_utc integer not null default 0 check (start_minute_utc between 0 and 1439),
    end_minute_utc integer not null default 480 check (end_minute_utc between 0 and 1439),
    counted_from timestamptz not null default now(),
    stopped_at timestamptz,
    stopped_micros bigint,
    check (not enabled or limit_micros is not null),
    check (stopped_at is not null or stopped_micros is null)
);
insert into fleet_guard default values;

create function fleet_stopped() returns boolean
language sql stable parallel safe
return exists (select 1 from fleet_guard where stopped_at is not null);
