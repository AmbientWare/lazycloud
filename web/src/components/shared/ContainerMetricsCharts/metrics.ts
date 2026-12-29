import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatCpu, formatTimestamp, timePattern } from "@/lib/format";

export type MetricDatum = {
  label: string;
  cpuUsed: number;
  cpuTotal: number;
  memoryUsed: number;
  memoryTotal: number;
  gpuMemoryUsed: number;
  gpuMemoryTotal: number;
  networkRecvRate: number | null;
  networkSentRate: number | null;
  diskReadRate: number | null;
  diskWriteRate: number | null;
};

export function buildMetricData(metrics: Schemas["ContainerMetrics"]): MetricDatum[] {
  const points = [...metrics.points].sort((a, b) => a.timestamp.localeCompare(b.timestamp));
  const pattern = timePattern(points[0]?.timestamp, points.at(-1)?.timestamp, metrics.step_seconds);
  return points.map((point) => {
    const intervalSeconds = point.interval_ms > 0 ? point.interval_ms / 1000 : null;
    return {
      label: formatTimestamp(point.timestamp, pattern),
      cpuUsed: point.cpu_millis,
      cpuTotal: metrics.cpu_total_millis,
      memoryUsed: point.memory_rss_bytes,
      memoryTotal: metrics.memory_total_bytes,
      gpuMemoryUsed: point.gpu_memory_used_bytes ?? 0,
      gpuMemoryTotal: point.gpu_memory_total_bytes ?? 0,
      networkRecvRate: perSecond(point.network_recv_bytes, intervalSeconds),
      networkSentRate: perSecond(point.network_sent_bytes, intervalSeconds),
      diskReadRate: perSecond(point.disk_read_bytes, intervalSeconds),
      diskWriteRate: perSecond(point.disk_write_bytes, intervalSeconds),
    };
  });
}

export function latestComputeReadout(data: MetricDatum[]) {
  const latest = data.at(-1);
  if (!latest) return null;
  const { networkRecvRate, networkSentRate, diskReadRate, diskWriteRate } = latest;
  return {
    cpu: formatCpu(latest.cpuUsed),
    memory: formatBytes(latest.memoryUsed),
    gpuMemory: latest.gpuMemoryTotal > 0 ? formatBytes(latest.gpuMemoryUsed) : null,
    network:
      networkRecvRate !== null && networkSentRate !== null
        ? `${formatBytesPerSecond(networkRecvRate)} in, ${formatBytesPerSecond(networkSentRate)} out`
        : null,
    disk:
      diskReadRate !== null && diskWriteRate !== null
        ? `${formatBytesPerSecond(diskReadRate)} read, ${formatBytesPerSecond(diskWriteRate)} written`
        : null,
  };
}

export function formatBytesPerSecond(value: number): string {
  return `${formatBytes(value)}/s`;
}

function perSecond(bytes: number, intervalSeconds: number | null): number | null {
  if (intervalSeconds === null) return null;
  return bytes / intervalSeconds;
}
