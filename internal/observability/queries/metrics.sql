-- name: InsertMetricSamples :execrows
-- One statement stores a batch from any number of hosts. A sample counts
-- only when its container is assigned to the host that sent it and it is
-- not older than what the rollup already folded.
insert into container_metric_samples (
    container_id, sampled_at, interval_ms, cpu_usage_usec, memory_rss_bytes, memory_swap_bytes,
    network_rx_bytes, network_tx_bytes, disk_read_bytes, disk_write_bytes,
    gpu_utilization_pct, gpu_memory_used_bytes, gpu_memory_total_bytes, gpu_type)
select s.container_id, s.sampled_at, s.interval_ms, s.cpu_usage_usec, s.memory_rss_bytes, s.memory_swap_bytes,
       s.network_rx_bytes, s.network_tx_bytes, s.disk_read_bytes, s.disk_write_bytes,
       nullif(s.gpu_utilization_pct, 'NaN'::real), nullif(s.gpu_memory_used_bytes, -1),
       nullif(s.gpu_memory_total_bytes, -1), nullif(s.gpu_type, '')
from (
    select unnest(@container_ids::uuid[]) as container_id, unnest(@host_ids::uuid[]) as host_id,
           unnest(@sampled_at::timestamptz[]) as sampled_at, unnest(@interval_ms::int[]) as interval_ms,
           unnest(@cpu_usage_usec::bigint[]) as cpu_usage_usec, unnest(@memory_rss_bytes::bigint[]) as memory_rss_bytes,
           unnest(@memory_swap_bytes::bigint[]) as memory_swap_bytes, unnest(@network_rx_bytes::bigint[]) as network_rx_bytes,
           unnest(@network_tx_bytes::bigint[]) as network_tx_bytes, unnest(@disk_read_bytes::bigint[]) as disk_read_bytes,
           unnest(@disk_write_bytes::bigint[]) as disk_write_bytes, unnest(@gpu_utilization_pct::real[]) as gpu_utilization_pct,
           unnest(@gpu_memory_used_bytes::bigint[]) as gpu_memory_used_bytes,
           unnest(@gpu_memory_total_bytes::bigint[]) as gpu_memory_total_bytes, unnest(@gpu_type::text[]) as gpu_type
) s
join containers c on c.id = s.container_id and c.host_id = s.host_id
-- A sample older than the rollup watermark would never be folded. The
-- share lock waits out a rollup in progress, so the watermark read is the
-- one the next rollup starts from.
join (select rolled_through from container_metric_rollup for share) w on s.sampled_at >= w.rolled_through
on conflict do nothing;

-- name: LockRollup :one
-- The row lock serializes rollups across scheduler replicas, so each minute
-- folds once. The window ends two minutes back, past any ingest transaction
-- still open, and spans at most ten minutes, so a pass after downtime stays
-- bounded and later passes catch up.
select rolled_through::timestamptz as from_ts,
       least(rolled_through + '10 minutes'::interval,
             date_trunc('minute', now() - '2 minutes'::interval))::timestamptz as to_ts
from container_metric_rollup
for update;

-- name: FoldMinutes :execrows
insert into container_metric_minutes (
    container_id, minute, samples, interval_ms, cpu_usage_usec, memory_rss_bytes, memory_swap_bytes,
    network_rx_bytes, network_tx_bytes, disk_read_bytes, disk_write_bytes,
    gpu_utilization_pct, gpu_memory_used_bytes, gpu_memory_total_bytes, gpu_type)
select container_id, date_trunc('minute', sampled_at), count(*), sum(interval_ms), sum(cpu_usage_usec),
       max(memory_rss_bytes), max(memory_swap_bytes), sum(network_rx_bytes), sum(network_tx_bytes),
       sum(disk_read_bytes), sum(disk_write_bytes), avg(gpu_utilization_pct)::real,
       max(gpu_memory_used_bytes), max(gpu_memory_total_bytes), max(gpu_type)
from container_metric_samples
where sampled_at >= @from_ts and sampled_at < @to_ts
group by 1, 2
on conflict (container_id, minute) do nothing;

-- name: AdvanceRollup :exec
update container_metric_rollup set rolled_through = @to_ts where rolled_through < @to_ts;

-- name: DeleteSamplesBefore :execrows
-- A bounded batch of the oldest expired samples.
delete from container_metric_samples
where ctid = any(array(
    select old.ctid from container_metric_samples old where old.sampled_at < @before order by old.sampled_at limit @max_rows));

-- name: DeleteMinutesBefore :execrows
delete from container_metric_minutes
where ctid = any(array(
    select old.ctid from container_metric_minutes old where old.minute < @before order by old.minute limit @max_rows));

-- name: ContainerMetricsScope :one
select c.cpu_millis, c.memory_bytes, c.created_at, c.stopped_at, now()::timestamptz as observed_at,
       (select rolled_through from container_metric_rollup)::timestamptz as rolled_through
from containers c
where c.id = @id and c.workspace_id = @workspace_id and c.release_id is not null;

-- name: SamplePoints :many
select date_bin(@step::interval, sampled_at, to_timestamp(0))::timestamptz as bucket,
       sum(interval_ms)::bigint as interval_ms, sum(cpu_usage_usec)::bigint as cpu_usage_usec,
       max(memory_rss_bytes)::bigint as memory_rss_bytes, max(memory_swap_bytes)::bigint as memory_swap_bytes,
       sum(network_rx_bytes)::bigint as network_rx_bytes, sum(network_tx_bytes)::bigint as network_tx_bytes,
       sum(disk_read_bytes)::bigint as disk_read_bytes, sum(disk_write_bytes)::bigint as disk_write_bytes,
       count(gpu_utilization_pct)::int as gpu_samples, coalesce(avg(gpu_utilization_pct), 0)::float8 as gpu_utilization_pct,
       coalesce(max(gpu_memory_used_bytes), 0)::bigint as gpu_memory_used_bytes,
       coalesce(max(gpu_memory_total_bytes), 0)::bigint as gpu_memory_total_bytes, coalesce(max(gpu_type), '')::text as gpu_type
from container_metric_samples
where container_id = @container_id and sampled_at >= @start_at and sampled_at < @end_at
group by 1
order by 1;

-- name: MinutePoints :many
select date_bin(@step::interval, minute, to_timestamp(0))::timestamptz as bucket,
       sum(interval_ms)::bigint as interval_ms, sum(cpu_usage_usec)::bigint as cpu_usage_usec,
       max(memory_rss_bytes)::bigint as memory_rss_bytes, max(memory_swap_bytes)::bigint as memory_swap_bytes,
       sum(network_rx_bytes)::bigint as network_rx_bytes, sum(network_tx_bytes)::bigint as network_tx_bytes,
       sum(disk_read_bytes)::bigint as disk_read_bytes, sum(disk_write_bytes)::bigint as disk_write_bytes,
       count(gpu_utilization_pct)::int as gpu_samples, coalesce(avg(gpu_utilization_pct), 0)::float8 as gpu_utilization_pct,
       coalesce(max(gpu_memory_used_bytes), 0)::bigint as gpu_memory_used_bytes,
       coalesce(max(gpu_memory_total_bytes), 0)::bigint as gpu_memory_total_bytes, coalesce(max(gpu_type), '')::text as gpu_type
from container_metric_minutes
where container_id = @container_id and minute >= @start_at and minute < @end_at
group by 1
order by 1;

-- name: WorkloadMetricPoints :many
-- What the workload's containers used per step, added up across them. The
-- minutes the rollup folded and the samples it has not are read in one
-- snapshot, so neither counts twice. Levels are weighted by the time each
-- point covers; the caller divides by the step's length.
with ran as (
    select c.id, c.cpu_millis, c.memory_bytes
    from containers c
    where c.workload_id = @workload_id
      and c.created_at < @end_at::timestamptz and (c.stopped_at is null or c.stopped_at >= @start_at::timestamptz)
), point as (
    select m.minute as at, ran.cpu_millis, ran.memory_bytes, m.interval_ms, m.cpu_usage_usec, m.memory_rss_bytes,
           m.gpu_memory_used_bytes, m.gpu_memory_total_bytes
    from container_metric_rollup r
    cross join ran
    join container_metric_minutes m on m.container_id = ran.id
         and m.minute >= @start_at::timestamptz and m.minute < least(@end_at::timestamptz, r.rolled_through)
    union all
    select s.sampled_at, ran.cpu_millis, ran.memory_bytes, s.interval_ms, s.cpu_usage_usec, s.memory_rss_bytes,
           s.gpu_memory_used_bytes, s.gpu_memory_total_bytes
    from container_metric_rollup r
    cross join ran
    join container_metric_samples s on s.container_id = ran.id
         and s.sampled_at >= greatest(@start_at::timestamptz, r.rolled_through) and s.sampled_at < @end_at::timestamptz
)
select date_bin(@step::interval, at, to_timestamp(0))::timestamptz as bucket,
       sum(interval_ms)::float8 as container_ms,
       sum(cpu_usage_usec)::float8 as cpu_usage_usec,
       sum(cpu_millis::float8 * interval_ms)::float8 as cpu_total_millis_ms,
       sum(memory_rss_bytes::float8 * interval_ms)::float8 as memory_rss_byte_ms,
       sum(memory_bytes::float8 * interval_ms)::float8 as memory_total_byte_ms,
       count(gpu_memory_total_bytes)::bigint as gpu_points,
       coalesce(sum(gpu_memory_used_bytes::float8 * interval_ms), 0)::float8 as gpu_memory_used_byte_ms,
       coalesce(sum(gpu_memory_total_bytes::float8 * interval_ms), 0)::float8 as gpu_memory_total_byte_ms
from point
group by 1
order by 1;

-- name: WorkloadEgress :many
-- The workload's billed egress per step. Pricing a quarter moves it from
-- egress_quarters to the ledger in one transaction.
select date_bin(@step::interval, e.at, to_timestamp(0))::timestamptz as bucket, sum(e.bytes)::bigint as bytes
from (
    select l.started_at as at, l.egress_bytes as bytes from ledger_entries l
    where l.source_kind = 'egress' and l.source_id = @workload_id
      and l.started_at >= @start_at and l.started_at < @end_at
    union all
    select q.quarter, q.bytes from egress_quarters q
    join apps a on a.id = q.app_id and a.workspace_id = q.workspace_id
    join workloads w on w.app_id = a.id and w.id = q.workload_id
    where w.id = @workload_id and q.quarter >= @start_at and q.quarter < @end_at
) e
group by 1
order by 1;
