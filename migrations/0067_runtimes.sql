update releases set spec = spec || '{"runtime": "python"}' where spec ? 'handler';

update releases set spec = spec #- '{image,python_version}' where spec -> 'pod' ? 'database';

alter table images alter column python_version drop not null;

-- Arguments and results are JSON in every runtime. A result in Python's own
-- encoding cannot be read any more; a task whose arguments are in it fails
-- when it runs, because null is not an arguments object.
delete from task_results where encoding <> 'json';
update task_inputs set data = 'null' where encoding <> 'json';
alter table task_results drop column encoding, drop column display;
alter table task_inputs drop column encoding;

-- Queue and map values are JSON too. Pickled ones start with 0x80, which no
-- JSON text does, and nothing can read them any more.
delete from map_entries where substring(data from 1 for 1) = '\x80'::bytea;
delete from queue_messages where substring(data from 1 for 1) = '\x80'::bytea;

-- Any language can serve a web app, so the kind is no longer named for
-- Python's interface. A workload's hostname carries a digest of its kind and
-- changes with it.
alter table workloads drop constraint workloads_kind_check;
alter table previews drop constraint previews_kind_check;
update workloads set kind = 'web' where kind = 'asgi';
update previews set kind = 'web' where kind = 'asgi';
update releases set spec = spec || '{"kind": "web"}' where spec ->> 'kind' = 'asgi';
update releases set spec = jsonb_set(spec, '{http,kind}', '"web"') where spec -> 'http' ->> 'kind' = 'asgi';
alter table workloads add check (kind in ('function', 'endpoint', 'web', 'pod', 'sandbox'));
alter table previews add check (kind in ('function', 'endpoint', 'web', 'realtime'));

create or replace function release_moves(spec jsonb) returns boolean
language sql immutable
return spec ->> 'kind' in ('function', 'endpoint', 'web')
    and coalesce((spec -> 'placement' ->> 'preemptible')::boolean, true)
    and coalesce(spec -> 'placement' ->> 'availability_zone', '') = ''
    and jsonb_array_length(coalesce(spec -> 'disks', '[]'::jsonb)) = 0;

update http_routes r
set subdomain = left(r.subdomain, -8) || left(encode(sha256(
    convert_to(a.workspace_id::text, 'UTF8') || '\x00'::bytea
    || convert_to(a.name, 'UTF8') || '\x00'::bytea
    || convert_to(w.name, 'UTF8') || '\x00'::bytea
    || convert_to(w.kind, 'UTF8')
), 'hex'), 8)
from workloads w join apps a on a.id = w.app_id
where w.id = r.workload_id and w.kind = 'web';

-- A contract holds JSON Schema alone. One with a Python-only type has none
-- to give and returns with the next deploy.
update releases set spec = spec - 'client_contract'
where jsonb_path_exists(spec, '$.client_contract.operation.** ? (@.python_type != "" || @.return_python_type != "" || @.python_default == true)');
update releases set spec = jsonb_set(spec, '{client_contract}', jsonb_build_object(
    'return_schema', coalesce(spec #> '{client_contract,operation,return_schema}', '{}'),
    'parameters', (
        select coalesce(jsonb_agg(jsonb_build_object(
            'name', p -> 'name', 'json_schema', coalesce(p -> 'json_schema', '{}'),
            'required', p -> 'required', 'default', p -> 'default',
            'kind', case p ->> 'parameter_kind'
                when 'positional_only' then 'positional'
                when 'keyword_only' then 'keyword'
                when 'var_positional' then 'rest_positional'
                when 'var_keyword' then 'rest_keyword'
                else 'either'
            end
        ) order by n), '[]')
        from jsonb_array_elements(spec #> '{client_contract,operation,parameters}') with ordinality as t (p, n)
    )
))
where spec -> 'client_contract' ? 'operation';
