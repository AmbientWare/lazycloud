import { useQuery } from "@tanstack/react-query";

import { MetricChart } from "@/components/shared/MetricChart";
import { EMPTY_BYTE_TICKS } from "@/components/shared/MetricChart/ticks";
import { PanelError } from "@/components/shared/PanelError";
import { ResourceCharts } from "@/components/shared/ResourceCharts";
import type { Schemas } from "@/lib/api/client";
import {
  countLabel,
  formatBytes,
  formatDuration,
  formatTimestamp,
  timePattern,
} from "@/lib/format";
import { performanceQueryOptions, workloadMetricsQueryOptions } from "@/lib/queries/deployments";
import type { MetricRange } from "@/lib/queries/metric-range";
import { servesRequests } from "@/lib/queries/tasks";

const COUNT_TICKS = [0, 4];
const DURATION_TICKS = [0, 1_000];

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
  const useError = metrics.data ? null : metrics.error;
  const callError = performance.data || workload.kind === "pod" ? null : performance.error;
  if (useError && callError) return <PanelError message={useError.message} layout="centered" />;
  return (
    <div
      aria-busy={metrics.isPending || performance.isPending}
      className="grid grid-cols-1 gap-x-6 gap-y-4 sm:grid-cols-2 2xl:grid-cols-3"
    >
      {callError ? (
        <PanelError message={callError.message} layout="centered" />
      ) : workload.kind === "pod" ? null : (
        <CallCharts kind={workload.kind} performance={performance.data} />
      )}
      {useError ? (
        <PanelError message={useError.message} layout="centered" />
      ) : (
        <UseCharts metrics={metrics.data} performance={performance.data} />
      )}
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
          { key: "succeeded", label: "Succeeded", shape: "bar", tone: "main" },
          { key: "failed", label: "Failed", shape: "bar", tone: "failed" },
          {
            key: "other",
            label: calls === "requests" ? "Closed by the caller" : "Unfinished or cancelled",
            shape: "bar",
            tone: "muted",
          },
        ]}
        emptyTicks={COUNT_TICKS}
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
          { key: "p95", label: "p95", shape: "line", tone: "main" },
          { key: "p50", label: "p50", shape: "line", tone: "muted" },
        ]}
        emptyTicks={DURATION_TICKS}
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
  const sent = egress.reduce((sum, row) => sum + row.bytes, 0);
  const started = performance?.buckets.reduce((sum, bucket) => sum + bucket.cold_starts, 0) ?? 0;
  const ran = rows.some((row) => row.containers > 0);
  const shared = { rows, compact: true, empty: metrics && !ran ? "No usage recorded" : undefined };

  return (
    <>
      <ResourceCharts {...shared} />
      <MetricChart
        compact
        title="Egress"
        rows={egress}
        series={[{ key: "bytes", label: "Sent", shape: "bar", tone: "main" }]}
        emptyTicks={EMPTY_BYTE_TICKS}
        format={formatBytes}
        readout={sent > 0 ? formatBytes(sent) : null}
        empty={metrics && sent === 0 ? "Nothing sent" : undefined}
      />
      <MetricChart
        {...shared}
        title="Containers"
        series={[{ key: "containers", label: "Running", shape: "step", tone: "main" }]}
        emptyTicks={COUNT_TICKS}
        format={(value) => value.toLocaleString()}
        readout={started > 0 ? countLabel(started, "start") : null}
      />
    </>
  );
}

const threeDigits = (average: number) => Number(average.toPrecision(3));

function levelRows(metrics: Schemas["WorkloadMetrics"]) {
  const pattern = timePattern(metrics.start, metrics.end, metrics.step_seconds);
  return metrics.points.map((point) => ({
    label: formatTimestamp(point.timestamp, pattern),
    containers: threeDigits(point.containers),
    cpuUsed: threeDigits(point.cpu_millis),
    cpuReserved: threeDigits(point.cpu_total_millis),
    memoryUsed: point.memory_rss_bytes,
    memoryReserved: point.memory_total_bytes,
    gpuMemoryUsed: point.gpu_memory_used_bytes ?? null,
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
