-- A release's warm minimum, the containers it keeps running without demand.
create or replace view release_shapes as
select r.id,
       (r.spec -> 'resources' ->> 'cpu_millis')::bigint as cpu_millis,
       ((r.spec -> 'resources' ->> 'memory_mib')::bigint * 1048576)::bigint as memory_bytes,
       release_mounters(r.spec) as mounters,
       release_gpus(r.spec) as gpu_count,
       coalesce(array(select jsonb_array_elements_text(r.spec -> 'resources' -> 'gpu')), '{}')::text[] as gpu_models,
       coalesce((r.spec -> 'placement' ->> 'preemptible')::boolean, true)::bool as preemptible,
       (coalesce(r.spec -> 'placement' ->> 'region', '') <> ''
        or coalesce(r.spec -> 'placement' ->> 'availability_zone', '') <> '')::bool as pinned,
       (coalesce(r.spec -> 'placement' ->> 'machine', '') <> '')::bool as machine,
       r.start_failures,
       case when r.start_failures > 0 then (
           select lc.stopped_at from containers lc
           where lc.release_id = r.id and lc.purpose = 'serve'
           order by lc.id desc limit 1
       ) end::timestamptz as last_stopped_at,
       coalesce((r.spec -> 'autoscaler' ->> 'min_containers')::int, 0)::int as min_containers
from releases r;
