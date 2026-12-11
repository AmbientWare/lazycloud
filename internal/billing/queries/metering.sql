-- name: TryMeteringLock :one
-- Held for the metering pass by its session, so replicas skip a pass
-- another is running.
select pg_try_advisory_lock(hashtextextended('billing-metering', 0))::bool;

-- name: ReleaseMeteringLock :exec
select pg_advisory_unlock(hashtextextended('billing-metering', 0));

-- name: MeteringClock :one
-- The pass's instant, where its look-back over stopped containers starts,
-- and observability's rollup watermark: ingest refuses samples older than
-- it, so a container's use before it is complete. A first pass looks back
-- over everything.
select now()::timestamptz as now,
       coalesce((select stopped_since from metering_state), 'epoch'::timestamptz)::timestamptz as stopped_since,
       (select rolled_through from container_metric_rollup)::timestamptz as measured_through;

-- name: MeteredContainers :many
-- Containers that still owe entries: the live set, read through its partial
-- indexes rather than the container history, and those that stopped since
-- the look-back began. A mirror build's container is the platform's and
-- bills no one. replaced_at is when the first of its replacements was
-- ready. A live container's held_from is when its oldest running attempt
-- started, which preemption may yet end. A stopped container's
-- preempted_from is when the first of its attempts that ended by preemption
-- on the platform's fleet started, and kept spans its other attempts that
-- ended after it. A connected account's lost host is not the platform's
-- preemption.
with metered as (
    select c.id, false as stopped from containers c
    where c.state <> 'stopped' and c.state in ('ready', 'draining') and c.ready_at is not null
      and not coalesce(c.stopped_at >= @since::timestamptz, false)
    union all
    select c.id, true from containers c
    where c.ready_at is not null and c.stopped_at >= @since::timestamptz
)
select c.id, c.workspace_id, c.image_build_id, c.cpu_millis, c.memory_bytes,
       c.gpu_count, c.gpu_type, c.rate_class, c.billing_owner,
       c.ready_at::timestamptz as ready_at, c.stopped_at, c.stop_reason, h.last_seen_at,
       w.id as workload_id, w.app_id, o.user_id as owner_id, u.billed_through,
       replaced.ready_at as replaced_at, held.started_at as held_from, preempted.started_at as preempted_from,
       coalesce(kept.starts, '{}')::timestamptz[] as kept_starts, coalesce(kept.ends, '{}')::timestamptz[] as kept_ends
from metered m
join containers c on c.id = m.id
left join lateral (
    select rc.ready_at from containers rc
    where rc.replaces = c.id and rc.ready_at is not null
    order by rc.ready_at limit 1
) replaced on true
join workspace_members o on o.workspace_id = c.workspace_id and o.role = 'owner'
left join hosts h on h.id = c.host_id
left join attempts held on not m.stopped and held.id = (
    select a.id from attempts a where a.container_id = c.id and a.state = 'running' order by a.started_at limit 1
)
left join attempts preempted on m.stopped and preempted.id = (
    select a.id from attempts a
    where a.container_id = c.id and a.preempted and c.billing_owner = 'platform_fleet'
    order by a.started_at limit 1
)
left join lateral (
    select array_agg(a.started_at order by a.started_at) as starts, array_agg(a.finished_at order by a.started_at) as ends
    from attempts a
    where a.container_id = c.id and not a.preempted and a.finished_at > preempted.started_at
) kept on true
left join releases r on r.id = c.release_id
left join workloads w on w.id = r.workload_id
left join usage_cursors u on u.source_kind = 'container' and u.source_id = c.id
left join image_builds b on b.id = c.image_build_id
where not coalesce(u.complete, false) and b.mirror is not true;

-- name: EnsureAccounts :exec
-- Creates the accounts that do not exist yet with their trial credit and
-- a balance holding it.
with created as (
    insert into billing_accounts (user_id)
    select unnest(@user_ids::uuid[])
    on conflict do nothing
    returning user_id, created_at
), trial as (
    insert into credit_lots (user_id, kind, source, amount_nanos, effective_at, expires_at)
    select user_id, 'trial', 'trial', @trial_nanos::bigint, created_at, created_at + make_interval(days => @trial_days::int)
    from created
)
insert into billing_balances (user_id, balance_nanos, month_started_at, recheck_at)
select user_id, @trial_nanos::bigint, date_trunc('month', created_at, 'UTC'),
       least(created_at + make_interval(days => @trial_days::int), date_trunc('month', created_at, 'UTC') + interval '1 month')
from created;

-- name: InsertLedgerEntries :exec
-- Entries already written are skipped, so a repeated batch adds nothing to
-- the hourly totals. An hour's total is split where credit the account has
-- not spent expired inside it, so every total is of usage that credit either
-- may pay all of or none of. Accounts with new cost become due for a rollup.
with entry as (
    insert into ledger_entries (
        source_kind, source_id, started_at, ended_at, user_id, workspace_id, app_id, workload_id, category,
        billing_owner, rate_class, gpu_type, gpu_count, cpu_millis, memory_bytes, pricing_version,
        container_nanos, cpu_nanos, memory_nanos, gpu_nanos, stored_bytes, attached_bytes, storage_nanos, attached_nanos,
        egress_bytes, egress_nanos, seats, seat_nanos, image_build_id, database_id)
    select e.source_kind, e.source_id, e.started_at, e.ended_at, e.user_id,
           nullif(e.workspace_id, '00000000-0000-0000-0000-000000000000'::uuid),
           nullif(e.app_id, '00000000-0000-0000-0000-000000000000'::uuid),
           nullif(e.workload_id, '00000000-0000-0000-0000-000000000000'::uuid),
           nullif(e.category, ''), e.billing_owner, e.rate_class, nullif(e.gpu_type, ''), e.gpu_count,
           e.cpu_millis, e.memory_bytes, e.pricing_version,
           e.container_nanos, e.cpu_nanos, e.memory_nanos, e.gpu_nanos,
           e.stored_bytes, e.attached_bytes, e.storage_nanos, e.attached_nanos, e.egress_bytes, e.egress_nanos,
           e.seats, e.seat_nanos, nullif(e.image_build_id, '00000000-0000-0000-0000-000000000000'::uuid),
           (select coalesce(n.replica_of, n.id) from databases n where n.workload_id = e.workload_id)
    from (
        select unnest(@source_kinds::text[]) as source_kind, unnest(@source_ids::uuid[]) as source_id, unnest(@started_ats::timestamptz[]) as started_at,
               unnest(@ended_ats::timestamptz[]) as ended_at, unnest(@user_ids::uuid[]) as user_id,
               unnest(@workspace_ids::uuid[]) as workspace_id, unnest(@app_ids::uuid[]) as app_id,
               unnest(@workload_ids::uuid[]) as workload_id, unnest(@categories::text[]) as category,
               unnest(@billing_owners::text[]) as billing_owner, unnest(@rate_classes::text[]) as rate_class,
               unnest(@gpu_types::text[]) as gpu_type, unnest(@gpu_counts::int[]) as gpu_count,
               unnest(@cpu_millis::bigint[]) as cpu_millis, unnest(@memory_bytes::bigint[]) as memory_bytes,
               unnest(@pricing_versions::text[]) as pricing_version,
               unnest(@container_nanos::bigint[]) as container_nanos, unnest(@cpu_nanos::bigint[]) as cpu_nanos,
               unnest(@memory_nanos::bigint[]) as memory_nanos, unnest(@gpu_nanos::bigint[]) as gpu_nanos,
               unnest(@stored_bytes::bigint[]) as stored_bytes, unnest(@attached_bytes::bigint[]) as attached_bytes,
               unnest(@storage_nanos::bigint[]) as storage_nanos, unnest(@attached_nanos::bigint[]) as attached_nanos,
               unnest(@egress_bytes::bigint[]) as egress_bytes, unnest(@egress_nanos::bigint[]) as egress_nanos,
               unnest(@seats::int[]) as seats, unnest(@seat_nanos::bigint[]) as seat_nanos,
               unnest(@image_build_ids::uuid[]) as image_build_id
    ) e
    on conflict (source_kind, source_id, started_at) do nothing
    returning user_id, started_at, cost_nanos, seat_nanos, workspace_id, app_id, workload_id, source_id, image_build_id, database_id
), billed as (
    select distinct unnest(array[workspace_id, app_id, workload_id, source_id, image_build_id, database_id]) as id from entry
), named as (
    insert into billed_names (id, name, workload_kind)
    select n.id, n.name, n.workload_kind
    from (
        select w.id, w.name, null::text as workload_kind from billed b join workspaces w on w.id = b.id
        union all
        select a.id, a.name, null from billed b join apps a on a.id = b.id
        union all
        select l.id, l.name, l.kind
        from billed b join workloads l on l.id = b.id
        union all
        select d.id, d.name, null from billed b join disks d on d.id = b.id
        union all
        select v.id, v.name, null from billed b join volumes v on v.id = b.id
        union all
        select n.id, n.name, null from billed b join databases n on n.id = b.id
        union all
        select g.id, i.id, null from billed b join image_builds g on g.id = b.id join images i on i.digest = g.image_digest
    ) n
    on conflict (id) do update set name = excluded.name
    where billed_names.name <> excluded.name
), hour as (
    insert into billing_hours (user_id, hour, cost_nanos, seat_nanos)
    select e.user_id,
           greatest(date_trunc('hour', e.started_at, 'UTC'),
                    (select max(l.expires_at) from credit_lots l
                     where l.user_id = e.user_id and l.expires_at <= e.started_at
                       and l.spent_nanos <> l.amount_nanos - l.reversed_nanos)),
           sum(e.cost_nanos)::bigint, sum(e.seat_nanos)::bigint
    from entry e
    group by 1, 2
    on conflict (user_id, hour) do update
    set cost_nanos = billing_hours.cost_nanos + excluded.cost_nanos,
        seat_nanos = billing_hours.seat_nanos + excluded.seat_nanos
    returning user_id
)
update billing_balances set due = true
where user_id in (select user_id from hour);

-- name: LotExpiries :many
-- When credit the owners have not spent expired inside the time a pass
-- bills, in order for each owner.
select user_id, expires_at::timestamptz as expires_at
from credit_lots
where user_id = any(@owners::uuid[]) and expires_at > @since::timestamptz and expires_at < @until::timestamptz
  and spent_nanos <> amount_nanos - reversed_nanos
order by user_id, expires_at;

-- name: AdvanceCursors :exec
insert into usage_cursors (source_kind, source_id, billed_through, complete, held, updated_at)
select c.kind, c.id, c.through, c.complete, case when c.stepped then c.held end, now()
from (select unnest(@kinds::text[]) as kind, unnest(@ids::uuid[]) as id, unnest(@through::timestamptz[]) as through,
             unnest(@complete::bool[]) as complete, unnest(@stepped::bool[]) as stepped, unnest(@held::bigint[]) as held) c
on conflict (source_kind, source_id) do update
set billed_through = greatest(usage_cursors.billed_through, excluded.billed_through),
    complete = usage_cursors.complete or excluded.complete,
    held = excluded.held,
    updated_at = now();

-- name: SetAccrued :exec
-- The unwritten cost and live container count of every account the pass
-- metered a container for; every other account's are zeroed.
with metered as (
    select a.user_id, a.accrued, a.live
    from (select unnest(@user_ids::uuid[]) as user_id, unnest(@accrued::bigint[]) as accrued,
                 unnest(@live::int[]) as live) a
), zeroed as (
    update billing_balances b set accrued_nanos = 0, live_containers = 0
    where (b.accrued_nanos <> 0 or b.live_containers > 0) and b.user_id not in (select user_id from metered)
)
update billing_balances b set accrued_nanos = metered.accrued, live_containers = metered.live
from metered
where b.user_id = metered.user_id and (b.accrued_nanos <> metered.accrued or b.live_containers <> metered.live);

-- name: RenameBilledWorkspaces :exec
update billed_names n set name = w.name
from workspaces w
where w.id = n.id and w.name <> n.name;

-- name: SetStoppedSince :exec
insert into metering_state (singleton, stopped_since) values (true, @stopped_since)
on conflict (singleton) do update set stopped_since = excluded.stopped_since;

-- name: PruneCursors :execrows
delete from usage_cursors u
using (
    select c.source_kind, c.source_id from usage_cursors c
    where (c.complete and c.source_kind = 'container' and c.updated_at < @complete_before::timestamptz)
       or (c.source_kind <> 'container' and c.updated_at < @gone_before::timestamptz)
    limit @row_limit
) old
where u.source_kind = old.source_kind and u.source_id = old.source_id;

-- name: MeteredVolumes :many
-- measured_at is when storage last measured size_bytes; a volume never
-- measured has no known size after its creation.
select v.id, v.workspace_id, v.size_bytes, v.created_at,
       coalesce(v.size_measured_at, v.created_at)::timestamptz as measured_at,
       coalesce(v.deleted_at, w.deletion_requested_at) as billing_ends_at,
       o.user_id as owner_id,
       u.billed_through, exists (select 1 from unfunded_periods p where p.user_id = o.user_id)::bool as waived
from volumes v
join workspaces w on w.id = v.workspace_id
join workspace_members o on o.workspace_id = v.workspace_id and o.role = 'owner'
left join usage_cursors u on u.source_kind = 'volume' and u.source_id = v.id
where not coalesce(u.complete, false);

-- name: MeteredDisks :many
-- attached_bytes is the declared size while a container holds the disk: it
-- took the lease, has not released it and has not stopped.
select d.id, d.workspace_id, d.stored_bytes, d.created_at,
       coalesce(d.deleted_at, w.deletion_requested_at) as billing_ends_at,
       (case when d.released_at is null and c.state <> 'stopped' then d.size_bytes else 0 end)::bigint as attached_bytes,
       o.user_id as owner_id, u.billed_through, u.held,
       exists (select 1 from unfunded_periods p where p.user_id = o.user_id)::bool as waived
from disks d
join workspaces w on w.id = d.workspace_id
join workspace_members o on o.workspace_id = d.workspace_id and o.role = 'owner'
left join containers c on c.id = d.holder_container_id
left join usage_cursors u on u.source_kind = 'disk' and u.source_id = d.id
where not coalesce(u.complete, false);

-- name: MeteredDatabaseStorage :many
-- A backup is kept while it is ready and has not expired. One no longer
-- kept ended when it expired, which deleting it makes now. It is read until
-- its last entry is written, whether or not a pass saw it kept, counted
-- with the kept backups taken before it. One that never became ready stored
-- nothing.
select 'database_volume'::text as kind, v.id, v.workspace_id, (v.size_gib::bigint * 1073741824)::bigint as bytes,
       v.created_at::timestamptz as billed_from,
       coalesce(v.delete_requested_at, w.deletion_requested_at) as billing_ends_at,
       d.workload_id, l.app_id, o.user_id as owner_id, u.billed_through, u.held,
       exists (select 1 from unfunded_periods p where p.user_id = o.user_id)::bool as waived
from block_volumes v
join workspaces w on w.id = v.workspace_id
join workspace_members o on o.workspace_id = v.workspace_id and o.role = 'owner'
left join databases d on d.block_volume_id = v.id
left join workloads l on l.id = d.workload_id
left join usage_cursors u on u.source_kind = 'database_volume' and u.source_id = v.id
where v.ec2_volume_id is not null and v.state <> 'lost' and not coalesce(u.complete, false)
union all
select 'database_backup', s.id, s.workspace_id,
       least(s.held_bytes, greatest(0, s.kept_bytes - s.included_bytes))::bigint,
       s.taken_at, least(s.ended_at, w.deletion_requested_at),
       d.workload_id, l.app_id, o.user_id, s.billed_through, null::bigint,
       exists (select 1 from unfunded_periods p where p.user_id = o.user_id)::bool
from (
    select b.id, b.workspace_id, b.database_id, b.taken_at, u.billed_through, u.complete, b.held_bytes,
           case when not b.kept then least(b.expires_at, now()) end as ended_at,
           (coalesce(sum(b.held_bytes) filter (where b.kept) over (partition by b.database_id order by b.taken_at, b.id), 0)
            + case when b.kept then 0 else b.held_bytes end)::bigint as kept_bytes,
           (sqlc.arg(included_disks)::bigint * 1073741824 * coalesce((
               select max(v.size_gib) from databases n
               join block_volumes v on v.id = n.block_volume_id
               where coalesce(n.replica_of, n.id) = b.database_id and n.deleted_at is null), 0))::bigint as included_bytes
    from (
        select k.id, k.workspace_id, k.database_id, k.taken_at, k.expires_at,
               coalesce(k.data_bytes, k.bytes, 0)::bigint as held_bytes,
               (k.state = 'ready' and (k.expires_at is null or k.expires_at > now())) as kept,
               (k.state = 'ready' or coalesce(k.data_bytes, k.bytes) is not null) as stored
        from block_volume_snapshots k
    ) b
    left join usage_cursors u on u.source_kind = 'database_backup' and u.source_id = b.id
    where b.kept or (b.stored and not coalesce(u.complete, false))
) s
join workspaces w on w.id = s.workspace_id
join workspace_members o on o.workspace_id = s.workspace_id and o.role = 'owner'
left join databases n on n.id = s.database_id
left join databases d on d.id = coalesce(n.replica_of, n.id)
left join workloads l on l.id = d.workload_id
where not coalesce(s.complete, false);

-- name: MeteredArtifacts :many
select a.workspace_id, a.app_id, coalesce(a.app_id, a.workspace_id)::uuid as source_id,
       sum(a.size_bytes)::bigint as stored_bytes, min(a.stored_at)::timestamptz as first_stored_at,
       w.deletion_requested_at as billing_ends_at,
       o.user_id as owner_id, u.billed_through,
       exists (select 1 from unfunded_periods p where p.user_id = o.user_id)::bool as waived
from artifacts a
join workspaces w on w.id = a.workspace_id
join workspace_members o on o.workspace_id = a.workspace_id and o.role = 'owner'
left join usage_cursors u on u.source_kind = 'artifacts' and u.source_id = coalesce(a.app_id, a.workspace_id)
where a.state = 'stored' and not coalesce(u.complete, false)
group by a.workspace_id, a.app_id, w.deletion_requested_at, o.user_id, u.billed_through;

-- name: WorkspaceOwesEntries :one
select (exists (
    select 1 from containers c
    left join usage_cursors u on u.source_kind = 'container' and u.source_id = c.id
    left join image_builds b on b.id = c.image_build_id
    where c.workspace_id = @workspace_id and c.ready_at is not null
      and c.stopped_at >= @since::timestamptz
      and not coalesce(u.complete, false) and b.mirror is not true
) or exists (
    select 1 from volumes v
    left join usage_cursors u on u.source_kind = 'volume' and u.source_id = v.id
    where v.workspace_id = @workspace_id and not coalesce(u.complete, false)
) or exists (
    select 1 from disks d
    left join usage_cursors u on u.source_kind = 'disk' and u.source_id = d.id
    where d.workspace_id = @workspace_id and not coalesce(u.complete, false)
) or exists (
    select 1 from artifacts a
    left join usage_cursors u on u.source_kind = 'artifacts' and u.source_id = coalesce(a.app_id, a.workspace_id)
    where a.workspace_id = @workspace_id and a.state = 'stored' and not coalesce(u.complete, false)
) or exists (
    select 1 from block_volumes v
    left join usage_cursors u on u.source_kind = 'database_volume' and u.source_id = v.id
    where v.workspace_id = @workspace_id and v.ec2_volume_id is not null and v.state <> 'lost'
      and not coalesce(u.complete, false)
) or exists (
    select 1 from block_volume_snapshots s
    left join usage_cursors u on u.source_kind = 'database_backup' and u.source_id = s.id
    where s.workspace_id = @workspace_id and not coalesce(u.complete, false)
      and (s.state = 'ready' or coalesce(s.data_bytes, s.bytes) is not null)
) or exists (
    select 1 from egress_quarters q where q.workspace_id = @workspace_id
))::bool;

-- name: MeteredSeats :many
-- Every account with more members than the smallest plan includes, counted
-- in distinct people across the workspaces it owns, or whose seat cursor
-- holds seats or does not say what it holds, with that cursor.
select a.user_id, a.terms_version, (a.complimentary_since is not null)::bool as complimentary,
       count(distinct m.user_id)::int as members, u.billed_through, u.held
from billing_accounts a
left join workspace_members o on o.user_id = a.user_id and o.role = 'owner'
left join workspace_members m on m.workspace_id = o.workspace_id
left join usage_cursors u on u.source_kind = 'seats' and u.source_id = a.user_id
group by a.user_id, u.billed_through, u.held
having count(distinct m.user_id) > @least_included::int or u.held > 0
    or (u.billed_through is not null and u.held is null);

-- name: SourceBilled :one
-- A deleted source is billed once its cursor is complete: a pass plans a
-- source it has never seen from its start to its end. A backup that never
-- became ready is not metered and has nothing to bill.
select (exists (
    select 1 from usage_cursors u where u.source_kind = @source_kind and u.source_id = @source_id and u.complete
) or (@source_kind::text = 'database_backup' and not exists (
    select 1 from block_volume_snapshots s where s.id = @source_id and (s.state = 'ready' or coalesce(s.data_bytes, s.bytes) is not null)
)))::bool;

-- name: RecordEgress :exec
insert into egress_quarters (workspace_id, app_id, workload_id, quarter, bytes)
values (@workspace_id, @app_id, @workload_id, @quarter, @bytes)
on conflict (workspace_id, app_id, workload_id, quarter) do update set bytes = egress_quarters.bytes + excluded.bytes;

-- name: AdvanceEgressCounters :many
with report as (
    select unnest(@container_ids::uuid[]) as container_id, unnest(@host_ids::uuid[]) as host_id,
           unnest(@counter_ids::uuid[]) as counter_id, unnest(@bytes::bigint[]) as bytes
), advanced as (
    insert into container_egress_counters as e (container_id, counter_id, bytes, added)
    select r.container_id, r.counter_id, r.bytes, r.bytes
    from report r
    join containers c on c.id = r.container_id and c.host_id = r.host_id and c.billing_owner = 'platform_fleet'
    order by r.container_id
    on conflict (container_id) do update
    set counter_id = excluded.counter_id, bytes = excluded.bytes,
        added = case when excluded.counter_id = e.counter_id then excluded.bytes - e.bytes else excluded.bytes end
    where excluded.counter_id > e.counter_id or (excluded.counter_id = e.counter_id and excluded.bytes > e.bytes)
    returning e.container_id, e.added
)
select c.workspace_id, w.app_id, w.id as workload_id, sum(a.added)::bigint as bytes
from advanced a
join containers c on c.id = a.container_id
join releases r on r.id = c.release_id
join workloads w on w.id = r.workload_id
where a.added > 0
group by c.workspace_id, w.app_id, w.id
order by c.workspace_id, w.app_id, w.id;

-- name: ClosedEgress :many
-- Quarters that closed before the edge's lag, locked so one pass prices
-- them; the pass deletes them with their entries.
with sends_no_more as (
    select w.id from workspaces w
    where w.state = 'deleting'
      and not exists (select 1 from containers c where c.workspace_id = w.id and c.state <> 'stopped')
)
select q.workspace_id, q.app_id, q.workload_id, q.quarter, q.bytes, o.user_id as owner_id
from egress_quarters q
join workspace_members o on o.workspace_id = q.workspace_id and o.role = 'owner'
where q.quarter < @before::timestamptz or q.workspace_id in (select id from sends_no_more)
order by q.quarter
limit @row_limit
for update of q skip locked;

-- name: DeleteEgress :exec
delete from egress_quarters q
using (select unnest(@workspace_ids::uuid[]) as workspace_id, unnest(@app_ids::uuid[]) as app_id,
              unnest(@workload_ids::uuid[]) as workload_id, unnest(@quarters::timestamptz[]) as quarter) d
where q.workspace_id = d.workspace_id and q.app_id = d.app_id and q.workload_id = d.workload_id and q.quarter = d.quarter;

-- name: MeasuredContainerUse :many
-- CPU core-seconds and memory byte-seconds each container used per metering
-- period of [start_at, end_at), read from observability's container
-- metrics: the samples while they are kept, and for minutes whose samples
-- expired the rollup's minutes, so no sample counts twice. A sample covers
-- the interval before it; a minute's memory is its peak.
with want as (
    select unnest(@container_ids::uuid[]) as id,
           unnest(@start_ats::timestamptz[]) as start_at,
           unnest(@end_ats::timestamptz[]) as end_at
), used as (
    select s.container_id, s.sampled_at as at, s.cpu_usage_usec,
           s.memory_rss_bytes::float8 * s.interval_ms / 1000 as memory_byte_seconds
    from want
    join container_metric_samples s on s.container_id = want.id
         and s.sampled_at >= want.start_at and s.sampled_at < want.end_at
    union all
    select m.container_id, m.minute as at, m.cpu_usage_usec,
           m.memory_rss_bytes::float8 * m.interval_ms / 1000 as memory_byte_seconds
    from want
    join container_metric_minutes m on m.container_id = want.id
         and m.minute >= want.start_at and m.minute < want.end_at
    where not exists (
        select 1 from container_metric_samples s
        where s.container_id = m.container_id and s.sampled_at >= m.minute and s.sampled_at < m.minute + interval '1 minute')
)
select container_id,
       date_bin(@period::interval, at, 'epoch'::timestamptz)::timestamptz as period,
       (sum(cpu_usage_usec) / 1e6)::float8 as core_seconds,
       sum(memory_byte_seconds)::float8 as memory_byte_seconds
from used
group by 1, 2;
