import { format, parseISO } from "date-fns";

import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatCpu } from "@/lib/format";

export type MetricDatum = {
  timestamp: string;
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
  return [...metrics.points]
    .sort((a, b) => a.timestamp.localeCompare(b.timestamp))
    .map((point) => {
      const intervalSeconds = point.interval_ms > 0 ? point.interval_ms / 1000 : null;
      return {
        timestamp: point.timestamp,
        label: formatSampleTime(point.timestamp),
        cpuUsed: point.cpu_millicores,
        cpuTotal: metrics.cpu_total_millicores,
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

type ComputeReadout = {
  cpu: string;
  memory: string;
  network: string | null;
};

export function latestComputeReadout(data: MetricDatum[]): ComputeReadout | null {
  const latest = data[data.length - 1];
  if (!latest) return null;
  const network =
    latest.networkRecvRate !== null && latest.networkSentRate !== null
      ? `↓ ${formatBytesPerSecond(latest.networkRecvRate)} ↑ ${formatBytesPerSecond(latest.networkSentRate)}`
      : null;
  return {
    cpu: formatCpu(latest.cpuUsed),
    memory: formatBytes(latest.memoryUsed),
    network,
  };
}

export function formatBytesPerSecond(value: number): string {
  return `${formatBytes(value)}/s`;
}

function perSecond(bytes: number, intervalSeconds: number | null): number | null {
  if (intervalSeconds === null) return null;
  return bytes / intervalSeconds;
}

function formatSampleTime(timestamp: string): string {
  try {
    return format(parseISO(timestamp), "HH:mm:ss");
  } catch {
    return timestamp;
  }
}
