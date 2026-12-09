-- Each live database's engine runs as a uid no other live database holds and
-- no image assigns. A new database takes the lowest uid free of live ones,
-- so the range only has to cover the databases alive at once. The lock
-- holds until the creating transaction ends, and each statement of a
-- volatile function sees what committed before it, so two creates never
-- take the same uid.
create function free_engine_uid() returns integer
language plpgsql volatile as $$
declare
    uid integer;
begin
    perform pg_advisory_xact_lock(hashtextextended('database-engine-uids', 0));
    select u into uid from generate_series(1048577, 2097151) u
    where not exists (select from databases d where d.engine_uid = u and d.deleted_at is null)
    order by u limit 1;
    if uid is null then
        raise exception 'every database engine uid is held';
    end if;
    return uid;
end
$$;

alter table databases add column engine_uid integer;

update databases d set engine_uid = 1048576 + n.n
from (select id, row_number() over (partition by deleted_at is null order by id)::integer as n
      from databases where replica_of is null) n
where d.id = n.id;

alter table databases alter column engine_uid set default free_engine_uid();

alter table databases add constraint databases_engine_uid_check check ((replica_of is null) = (engine_uid is not null));

create unique index databases_live_engine_uid on databases (engine_uid) where deleted_at is null;
