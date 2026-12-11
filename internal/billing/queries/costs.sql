-- name: BoundCostReads :exec
-- Bounds the cost reads of the caller's transaction and has the server stop
-- one whose client has gone: behind a pooler the driver's cancel request
-- does not reach the backend that runs the query. The reads are not
-- compiled: PostgreSQL compiles a plan by its estimated cost, which counts
-- the split by task whether or not the question asks for it, and compiling
-- takes longer than most cost reads.
select set_config('statement_timeout', @timeout_ms::text, true),
       set_config('client_connection_check_interval', @client_check_ms::text, true),
       set_config('jit', 'off', true);

-- name: CostRows :many
-- The window's entries are read once through the payer index. Grouped by
-- task, a container's entries are split among its runs from the runs' side:
-- each attempt of a container the window bills reads the entries it ran in
-- through the ledger's key, which works because no entry is longer than
-- @period_seconds. The read grows with the window's entries and with those
-- containers' attempts, never with one times the other.
with entry as (
    select e.*
    from ledger_entries e
    where e.user_id = @user_id and e.started_at >= @start_at and e.started_at < @end_at
      and (sqlc.narg(workspace_id)::uuid is null or e.workspace_id = sqlc.narg(workspace_id)::uuid)
      and (sqlc.narg(app_id)::uuid is null or e.app_id = sqlc.narg(app_id)::uuid)
      and (sqlc.narg(workload_id)::uuid is null or e.workload_id = sqlc.narg(workload_id)::uuid)
      and (@category::text = ''
           or (@category::text = 'image-build' and e.category = 'image-build')
           or (@category::text = 'disk' and e.category = 'disk')
           or (@category::text = 'volume' and e.category = 'volume')
           or (@category::text = 'seats' and e.category = 'seats')
           or (@category::text = 'database' and e.database_id is not null)
           or (@category::text = 'unattributed' and e.app_id is null
               and coalesce(e.category, '') not in ('image-build', 'disk', 'volume', 'seats')))
), container as (
    select distinct e.source_id as id
    from entry e
    where @by_task::bool and e.source_kind = 'container' and e.category is null
), run as (
    -- The offsets keep each step a read by key: of the attempts of one
    -- container, and below of the entries one attempt ran in.
    select c.id as container_id, a.task_id, a.started_at, a.finished_at,
           a.started_at - make_interval(secs => @period_seconds::float8) as entries_after
    from container c
    cross join lateral (
        select f.task_id, f.started_at, f.finished_at
        from attempts f
        where f.container_id = c.id and f.finished_at > @start_at
          and f.started_at - make_interval(secs => @period_seconds::float8) < @end_at
        offset 0
    ) a
    union all
    select c.id, a.task_id, a.started_at, 'infinity'::timestamptz,
           a.started_at - make_interval(secs => @period_seconds::float8)
    from container c
    cross join lateral (
        select r.task_id, r.started_at
        from attempts r
        where r.container_id = c.id and r.state = 'running' and r.finished_at is null
          and r.started_at - make_interval(secs => @period_seconds::float8) < @end_at
        offset 0
    ) a
), split as (
    -- Each entry of a container once with no task, for the time no run
    -- used, and once for each attempt that ran in it. Runs that add up to
    -- more than the length of the entry share it in proportion.
    select u.*,
           (case when u.task_id is null
                 then 1 - sum(u.ran_seconds) over (partition by u.source_id, u.started_at)
                          / greatest(extract(epoch from u.ended_at - u.started_at)::float8,
                                     sum(u.ran_seconds) over (partition by u.source_id, u.started_at))
                 else u.ran_seconds / greatest(extract(epoch from u.ended_at - u.started_at)::float8,
                                               sum(u.ran_seconds) over (partition by u.source_id, u.started_at))
            end)::float8 as share
    from (
        select e.*, null::uuid as task_id, 0::float8 as ran_seconds
        from entry e
        where @by_task::bool and e.source_kind = 'container' and e.category is null
        union all
        select e.*, a.task_id,
               extract(epoch from least(a.finished_at, e.ended_at) - greatest(a.started_at, e.started_at))::float8 as ran_seconds
        from run a
        cross join lateral (
            select o.* from ledger_entries o
            where o.source_kind = 'container' and o.source_id = a.container_id
              and o.started_at > a.entries_after and o.started_at < a.finished_at and o.ended_at > a.started_at
            offset 0
        ) e
        -- The entries of a container share its workspace, app and workload,
        -- so those of a container the window kept pass its other filters.
        -- These stay outside the read by key, which the payer index must
        -- not serve: it would read all the entries of the account in the
        -- time of each attempt.
        where e.user_id = @user_id and e.started_at >= @start_at and e.started_at < @end_at and e.category is null
    ) u
), page as (
select g.workspace_key::uuid as workspace_key, g.app_key::uuid as app_key, g.workload_key::uuid as workload_key, g.task_key::uuid as task_key,
       g.category::text as category, g.storage_key::uuid as storage_key, g.build_key::uuid as build_key,
       round(sum(g.cost_nanos))::bigint as cost_nanos,
       round(sum(g.container_nanos))::bigint as container_nanos,
       round(sum(g.cpu_nanos))::bigint as cpu_nanos,
       round(sum(g.memory_nanos))::bigint as memory_nanos,
       round(sum(g.gpu_nanos))::bigint as gpu_nanos,
       round(sum(g.volume_nanos))::bigint as volume_nanos,
       round(sum(g.disk_nanos))::bigint as disk_nanos,
       round(sum(g.egress_nanos))::bigint as egress_nanos,
       round(sum(g.seat_nanos))::bigint as seat_nanos,
       sum(g.egress_gib)::float8 as egress_gib,
       sum(g.seconds)::float8 as seconds,
       sum(g.core_seconds)::float8 as core_seconds,
       sum(g.gib_seconds)::float8 as gib_seconds,
       sum(g.card_seconds)::float8 as card_seconds,
       sum(g.volume_gib_seconds)::float8 as volume_gib_seconds,
       sum(g.disk_gib_seconds)::float8 as disk_gib_seconds,
       sum(g.seat_seconds)::float8 as seat_seconds
from (
    select coalesce(e.workspace_id, '00000000-0000-0000-0000-000000000000'::uuid) as workspace_key,
           (case when e.database_id is null then coalesce(e.app_id, '00000000-0000-0000-0000-000000000000'::uuid)
                 else '00000000-0000-0000-0000-000000000000'::uuid end) as app_key,
           (case when @by_workload::bool and e.database_id is null then coalesce(e.workload_id, '00000000-0000-0000-0000-000000000000'::uuid)
                 else '00000000-0000-0000-0000-000000000000'::uuid end) as workload_key,
           coalesce(e.task_id, '00000000-0000-0000-0000-000000000000'::uuid) as task_key,
           (case when e.database_id is not null then 'database'
                 when e.category in ('image-build', 'disk', 'volume', 'seats') then e.category
                 when e.category = 'artifacts' and @by_workload::bool then 'artifacts'
                 else '' end)::text as category,
           (case when e.database_id is not null then e.database_id
                 when e.category in ('disk', 'volume') then e.source_id
                 else '00000000-0000-0000-0000-000000000000'::uuid end) as storage_key,
           (case when @by_task::bool then coalesce(e.image_build_id, '00000000-0000-0000-0000-000000000000'::uuid)
                 else '00000000-0000-0000-0000-000000000000'::uuid end) as build_key,
           e.cost_nanos * e.share as cost_nanos, e.container_nanos * e.share as container_nanos,
           e.cpu_nanos * e.share as cpu_nanos, e.memory_nanos * e.share as memory_nanos, e.gpu_nanos * e.share as gpu_nanos,
           (case when e.source_kind in ('volume', 'artifacts', 'database_backup') then e.storage_nanos else 0 end) * e.share as volume_nanos,
           (case when e.source_kind in ('disk', 'database_volume')
                 then e.storage_nanos + e.attached_nanos else 0 end) * e.share as disk_nanos,
           e.egress_nanos * e.share as egress_nanos, e.egress_bytes / 1073741824.0 * e.share as egress_gib,
           e.seat_nanos * e.share as seat_nanos,
           (case when e.source_kind = 'container' then extract(epoch from e.ended_at - e.started_at) else 0 end) * e.share as seconds,
           e.cpu_millis / 1000.0 * extract(epoch from e.ended_at - e.started_at) * e.share as core_seconds,
           e.memory_bytes / 1073741824.0 * extract(epoch from e.ended_at - e.started_at) * e.share as gib_seconds,
           e.gpu_count * extract(epoch from e.ended_at - e.started_at) * e.share as card_seconds,
           (case when e.source_kind in ('volume', 'artifacts', 'database_backup')
                 then e.stored_bytes / 1073741824.0 * extract(epoch from e.ended_at - e.started_at) else 0 end) * e.share as volume_gib_seconds,
           (case when e.source_kind in ('disk', 'database_volume')
                 then e.stored_bytes / 1073741824.0 * extract(epoch from e.ended_at - e.started_at) else 0 end) * e.share as disk_gib_seconds,
           e.seats * extract(epoch from e.ended_at - e.started_at) * e.share as seat_seconds
    from (
        select e.*, null::uuid as task_id, 0::float8 as ran_seconds, 1::float8 as share
        from entry e
        where not (@by_task::bool and e.source_kind = 'container' and e.category is null)
        union all
        select s.* from split s
    ) e
    where e.share > 1e-9
) g
group by 1, 2, 3, 4, 5, 6, 7
having not @has_cursor::bool
    or round(sum(g.cost_nanos)) < @after_cost::bigint
    or (round(sum(g.cost_nanos)) = @after_cost::bigint
        and (g.workspace_key, g.app_key, g.workload_key, g.task_key, g.category, g.storage_key, g.build_key)
            > (@after_workspace::uuid, @after_app::uuid, @after_workload::uuid, @after_task::uuid, @after_category::text,
               @after_storage::uuid, @after_build::uuid))
order by 8 desc, 1, 2, 3, 4, 5, 6, 7
limit @row_limit
)
select pg.*, wn.name as workspace_name, an.name as app_name,
       ln.name as workload_name, ln.workload_kind, sn.name as storage_name,
       bn.name as image_id, dn.name as database_name,
       coalesce(db.deleted_at is not null, true)::bool as database_deleted,
       coalesce(w.state <> 'active', true)::bool as workspace_deleted,
       coalesce(a.state = 'deleted', true)::bool as app_deleted,
       coalesce(wl.desired_state = 'deleted', true)::bool as workload_deleted,
       coalesce(d.state <> 'active', v.state <> 'active', true)::bool as storage_deleted
from page pg
left join workspaces w on w.id = pg.workspace_key
left join apps a on a.id = pg.app_key
left join workloads wl on wl.id = pg.workload_key
left join disks d on d.id = pg.storage_key
left join volumes v on v.id = pg.storage_key
left join databases db on db.id = pg.storage_key and pg.category = 'database'
left join billed_names dn on dn.id = pg.storage_key and pg.category = 'database'
left join billed_names wn on wn.id = pg.workspace_key
left join billed_names an on an.id = pg.app_key
left join billed_names ln on ln.id = pg.workload_key
left join billed_names sn on sn.id = pg.storage_key
left join billed_names bn on bn.id = pg.build_key
order by pg.cost_nanos desc, pg.workspace_key, pg.app_key, pg.workload_key, pg.task_key, pg.category, pg.storage_key, pg.build_key;

-- name: WindowCost :one
select coalesce(sum(e.cost_nanos), 0)::bigint
from ledger_entries e
where e.user_id = @user_id and e.started_at >= @start_at and e.started_at < @end_at
  and (sqlc.narg(workspace_id)::uuid is null or e.workspace_id = sqlc.narg(workspace_id)::uuid)
  and (sqlc.narg(app_id)::uuid is null or e.app_id = sqlc.narg(app_id)::uuid)
  and (sqlc.narg(workload_id)::uuid is null or e.workload_id = sqlc.narg(workload_id)::uuid)
  and (@category::text = ''
       or (@category::text = 'image-build' and e.category = 'image-build')
       or (@category::text = 'disk' and e.category = 'disk')
       or (@category::text = 'volume' and e.category = 'volume')
       or (@category::text = 'seats' and e.category = 'seats')
       or (@category::text = 'database' and e.database_id is not null)
       or (@category::text = 'unattributed' and e.app_id is null
           and coalesce(e.category, '') not in ('image-build', 'disk', 'volume', 'seats')));

-- name: CostBuckets :many
-- Cost per whole bucket from the window's start and invoice line; only
-- buckets with cost.
select floor(extract(epoch from e.started_at - @start_at::timestamptz) / @width_seconds::float8)::int as bucket,
       (case e.source_kind when 'container' then 'compute_runtime' when 'disk' then 'disk' when 'database_volume' then 'disk'
             when 'egress' then 'network_egress' when 'seats' then 'seats' else 'volume_storage' end)::text as dimension,
       sum(e.cost_nanos)::bigint as cost_nanos
from ledger_entries e
where e.user_id = @user_id and e.started_at >= @start_at::timestamptz and e.started_at < @end_at::timestamptz
group by 1, 2
order by 1, 2;

-- name: SubscriptionCovered :one
select coalesce(sum(subscription_nanos), 0)::bigint
from billing_hours
where user_id = @user_id and hour >= @start_at::timestamptz and hour < @end_at::timestamptz;

-- name: WorkspaceArtifactCost :one
-- What the workspace's stored artifacts cost from @since, read through the
-- ledger's source key: artifacts are metered per app, and artifacts no app
-- owns under the workspace's own id.
select coalesce(sum(l.cost_nanos), 0)::bigint
from (
    select a.id as source_id from apps a where a.workspace_id = @workspace_id
    union all
    select w.id from workspaces w where w.id = @workspace_id
) s
join ledger_entries l on l.source_kind = 'artifacts' and l.source_id = s.source_id and l.started_at >= @since;
