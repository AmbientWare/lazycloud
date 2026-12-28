create function cost_section(category text, database_id uuid) returns text
language sql immutable parallel safe
return case when database_id is not null then 'database'
            when category in ('disk', 'volume') then 'storage'
            when category in ('image-build', 'seats') then category
            else 'app' end;
