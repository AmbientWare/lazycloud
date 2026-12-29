import { useQuery } from "@tanstack/react-query";

import { MetricChart } from "@/components/shared/MetricChart";
import { EMPTY_BYTE_TICKS, EMPTY_CPU_TICKS } from "@/components/shared/MetricChart/ticks";
import { PanelError } from "@/components/shared/PanelError";
import type { Schemas } from "@/lib/api/client";
import {
  countLabel,
  formatBytes,
  formatCpu,
  formatDuration,
  formatTimestamp,
  timePattern,
} from "@/lib/format";
import { performanceQueryOptions, workloadMetricsQueryOptions } from "@/lib/queries/deployments";
import type { MetricRange } from "@/lib/queries/metric-range";
import { servesRequests } from "@/lib/queries/tasks";

const COUNT_TICKS = [0, 1, 2, 3, 4];
const DURATION_TICKS = [0, 250, 500, 750, 1_000];
const RESERVED_COLOR = "var(--muted-foreground)";

export function WorkloadCharts({
  workspace,
  workload,
  range,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  range: MetricRange;
}) {
  const metrics = useQuery(workloadMetricsQueryOptions(workspace, workload, range));
  const performance = useQuery(performanceQueryOptions(workspace, workload, range));
  const error = metrics.error ?? performance.error;
  if (error && !(metrics.data && performance.data)) {
    return <PanelError message={error.message} layout="centered" />;
  }
  return (
    <div
      aria-busy={metrics.isPending || performance.isPending}
      className="grid grid-cols-1 gap-x-6 gap-y-4 sm:grid-cols-2 2xl:grid-cols-3"
    >
      {workload.kind === "pod" ? null : (
        <CallCharts kind={workload.kind} performance={performance.data} />
      )}
      <UseCharts metrics={metrics.data} performance={performance.data} />
    </div>
  );
}

function CallCharts({
  kind,
  performance,
}: {
  kind: Schemas["WorkloadKind"];
  performance: Schemas["WorkloadPerformance"] | undefined;
}) {
  const calls = servesRequests(kind) ? "requests" : "tasks";
  const rows = performance ? callRows(performance) : [];
  const total = rows.reduce((sum, row) => sum + row.succeeded + row.failed + row.other, 0);
  const failed = rows.reduce((sum, row) => sum + row.failed, 0);
  const latest = rows.filter((row) => row.p95 !== null).at(-1);
  const empty = performance && total === 0 ? `No ${calls}` : undefined;

  return (
    <>
      <MetricChart
        compact
        title={calls === "requests" ? "Requests" : "Tasks"}
        rows={rows}
        series={[
          { key: "succeeded", label: "Succeeded", color: "var(--positive)", shape: "bar" },
          { key: "failed", label: "Failed", color: "var(--destructive)", shape: "bar" },
          {
            key: "other",
            label: calls === "requests" ? "Closed by the caller" : "Unfinished or cancelled",
            color: "var(--muted-foreground)",
            shape: "bar",
          },
        ]}
        ticks={COUNT_TICKS}
        format={(value) => value.toLocaleString()}
        readout={
          total > 0 ? (
            <>
              {total.toLocaleString()}
              {failed > 0 ? (
                <span className="text-destructive">, {failed.toLocaleString()} failed</span>
              ) : null}
            </>
          ) : null
        }
        empty={empty}
      />
      <MetricChart
        compact
        title="Duration"
        rows={rows}
        series={[
          { key: "p95", label: "p95", color: "var(--chart-3)", shape: "line" },
          { key: "p50", label: "p50", color: "var(--muted-foreground)", shape: "dashed" },
        ]}
        ticks={DURATION_TICKS}
        format={formatDuration}
        readout={
          latest && latest.p50 !== null && latest.p95 !== null
            ? `p50 ${formatDuration(latest.p50)}, p95 ${formatDuration(latest.p95)}`
            : null
        }
        empty={performance && !latest ? `No finished ${calls}` : undefined}
      />
    </>
  );
}

function UseCharts({
  metrics,
  performance,
}: {
  metrics: Schemas["WorkloadMetrics"] | undefined;
  performance: Schemas["WorkloadPerformance"] | undefined;
}) {
  const rows = metrics ? levelRows(metrics) : [];
  const egress = metrics ? egressRows(metrics) : [];
  const latest = rows.at(-1);
  const sent = egress.reduce((sum, row) => sum + row.bytes, 0);
  const started = performance?.buckets.reduce((sum, bucket) => sum + bucket.cold_starts, 0) ?? 0;
  const ran = rows.some((row) => row.containers > 0);
  const shared = { rows, compact: true, empty: metrics && !ran ? "No containers ran" : undefined };

  return (
    <>
      <MetricChart
        {...shared}
        title="CPU"
        series={[
          { key: "cpu", label: "Used", color: "var(--chart-1)", shape: "area" },
          { key: "cpuReserved", label: "Reserved", color: RESERVED_COLOR, shape: "dashed" },
        ]}
        ticks={EMPTY_CPU_TICKS}
        format={formatCpu}
        readout={latest && ran ? ofReserved(latest.cpu, latest.cpuReserved, formatCpu) : null}
      />
      <MetricChart
        {...shared}
        title="Memory"
        series={[
          { key: "memory", label: "Used", color: "var(--chart-2)", shape: "area" },
          { key: "memoryReserved", label: "Reserved", color: RESERVED_COLOR, shape: "dashed" },
        ]}
        ticks={EMPTY_BYTE_TICKS}
        format={formatBytes}
        readout={
          latest && ran ? ofReserved(latest.memory, latest.memoryReserved, formatBytes) : null
        }
      />
      {rows.some((row) => row.gpuMemoryTotal !== null) ? (
        <MetricChart
          {...shared}
          title="GPU memory"
          series={[
            { key: "gpuMemory", label: "Used", color: "var(--chart-3)", shape: "area" },
            { key: "gpuMemoryTotal", label: "Total", color: RESERVED_COLOR, shape: "dashed" },
          ]}
          ticks={EMPTY_BYTE_TICKS}
          format={formatBytes}
          readout={
            latest?.gpuMemory != null && latest.gpuMemoryTotal !== null
              ? ofReserved(latest.gpuMemory, latest.gpuMemoryTotal, formatBytes)
              : null
          }
        />
      ) : null}
      <MetricChart
        compact
        title="Egress"
        rows={egress}
        series={[{ key: "bytes", label: "Sent", color: "var(--chart-5)", shape: "bar" }]}
        ticks={EMPTY_BYTE_TICKS}
        format={formatBytes}
        readout={sent > 0 ? formatBytes(sent) : null}
        empty={metrics && sent === 0 ? "Nothing sent" : undefined}
      />
      <MetricChart
        {...shared}
        title="Containers"
        series={[{ key: "containers", label: "Running", color: "var(--chart-4)", shape: "area" }]}
        ticks={COUNT_TICKS}
        format={(value) => Number(value.toFixed(1)).toLocaleString()}
        readout={started > 0 ? countLabel(started, "start") : null}
      />
    </>
  );
}

function ofReserved(used: number, reserved: number, format: (value: number) => string): string {
  return `${format(used)} of ${format(reserved)}`;
}

function levelRows(metrics: Schemas["WorkloadMetrics"]) {
  const pattern = timePattern(metrics.start, metrics.end, metrics.step_seconds);
  return metrics.points.map((point) => ({
    label: formatTimestamp(point.timestamp, pattern),
    containers: point.containers,
    cpu: point.cpu_millis,
    cpuReserved: point.cpu_total_millis,
    memory: point.memory_rss_bytes,
    memoryReserved: point.memory_total_bytes,
    gpuMemory: point.gpu_memory_used_bytes ?? null,
    gpuMemoryTotal: point.gpu_memory_total_bytes ?? null,
  }));
}

function egressRows({ start, end, egress }: Schemas["WorkloadMetrics"]) {
  const pattern = timePattern(start, end, egress.step_seconds);
  return egress.points.map((point) => ({
    label: formatTimestamp(point.timestamp, pattern),
    bytes: point.bytes,
  }));
}

function callRows(performance: Schemas["WorkloadPerformance"]) {
  const { start, end, step_seconds: stepSeconds } = performance;
  const pattern = timePattern(start, end, stepSeconds);
  const buckets = new Map(
    performance.buckets.map((bucket) => [Date.parse(bucket.timestamp), bucket] as const),
  );
  const rows = [];
  for (let at = Date.parse(start); at < Date.parse(end); at += stepSeconds * 1000) {
    const bucket = buckets.get(at);
    const counts = bucket?.status_counts;
    rows.push({
      label: formatTimestamp(new Date(at).toISOString(), pattern),
      succeeded: counts?.succeeded ?? 0,
      failed: counts?.failed ?? 0,
      other: counts ? counts.queued + counts.running + counts.cancelled : 0,
      p50: bucket?.p50_ms ?? null,
      p95: bucket?.p95_ms ?? null,
    });
  }
  return rows;
}
