import { format, formatDistanceStrict, parseISO } from "date-fns";

import type { Schemas } from "@/lib/api/client";

type RowValue = string | number | boolean | null | undefined;

export function displayValue(value: RowValue): string {
  if (value === null || value === undefined || value === "") return "None";
  if (typeof value === "boolean") return value ? "Yes" : "No";
  if (typeof value === "number") return Intl.NumberFormat().format(value);
  if (isTimestamp(value)) return relativeTime(value);
  return value;
}

/**
 * How far a moment is from now. One that has happened reads "just now" when
 * a clock ahead of this one stamped it; `upcoming` marks one that is due.
 */
export function relativeTime(
  value: string | undefined,
  now = Date.now(),
  { upcoming = false }: { upcoming?: boolean } = {},
): string {
  if (!value) return "None";
  try {
    const moment = parseISO(value);
    if (!upcoming && moment.getTime() > now) return "just now";
    return formatDistanceStrict(moment, now, { addSuffix: true });
  } catch {
    return value;
  }
}

export function formatTimestamp(value: string, pattern: string): string {
  try {
    return format(parseISO(value), pattern);
  } catch {
    return value;
  }
}

/** The shortest time format that tells the points of a chart apart. */
export function timePattern(
  start: string | undefined,
  end: string | undefined,
  stepSeconds: number,
): string {
  const spanMs = (parseMs(end) ?? 0) - (parseMs(start) ?? 0);
  if (spanMs >= 24 * 3_600_000) return "MMM d, HH:mm";
  return stepSeconds < 60 ? "HH:mm:ss" : "HH:mm";
}

export function exactTime(value: string | number): string {
  const timestamp = new Date(value);
  return Number.isNaN(timestamp.getTime()) ? String(value) : timestamp.toLocaleString();
}

export const RANGE_LABELS = {
  "6h": "6 hours",
  "24h": "24 hours",
  "7d": "7 days",
  "30d": "30 days",
  month: "This month",
} as const;

export function shortId(id: string): string {
  return id.slice(-8);
}

export function countLabel(value: number, singular: string, plural = `${singular}s`): string {
  return `${value.toLocaleString()} ${value === 1 ? singular : plural}`;
}

export function humanize(value: string): string {
  const spaced = value.replaceAll("_", " ");
  return spaced.charAt(0).toUpperCase() + spaced.slice(1);
}

const WORKLOAD_KIND_LABELS: Record<Schemas["WorkloadKind"], string> = {
  function: "Function",
  endpoint: "Endpoint",
  web: "Web app",
  pod: "Pod",
  sandbox: "Sandbox",
};

export function workloadKindLabel(
  kind: Schemas["WorkloadKind"],
  role?: Schemas["PodRole"],
): string {
  return role === "devbox" ? "Devbox" : WORKLOAD_KIND_LABELS[kind];
}

export function shareLabel(share: number): string {
  if (!Number.isFinite(share) || share <= 0) return "0%";
  const percent = share * 100;
  if (percent < 0.1) return "<0.1%";
  if (percent < 10) return `${percent.toFixed(1)}%`;
  return `${Math.round(percent)}%`;
}

export type TaskActivityBand = "succeeded" | "inFlight" | "failed" | "other";

export function formatDuration(
  milliseconds: number,
  { minUnit = "ms" }: { minUnit?: "ms" | "s" } = {},
): string {
  const ms = Math.max(milliseconds, 0);
  if (ms < 1_000 && minUnit === "ms") return `${Math.round(ms)}ms`;
  const seconds = ms / 1_000;
  if (seconds < 60) return `${seconds.toFixed(1).replace(/\.0$/, "")}s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return pair(minutes, "m", Math.round(seconds % 60), "s");
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return pair(hours, "h", minutes % 60, "m");
  return pair(Math.floor(hours / 24), "d", hours % 24, "h");
}

function pair(major: number, majorUnit: string, minor: number, minorUnit: string): string {
  return minor ? `${major}${majorUnit} ${minor}${minorUnit}` : `${major}${majorUnit}`;
}

export function parseMs(value: string | null | undefined): number | null {
  if (!value) return null;
  const ms = Date.parse(value);
  return Number.isNaN(ms) ? null : ms;
}

export function elapsedMs(
  startedAt: string | null | undefined,
  finishedAt: string | null | undefined,
  now?: number,
): number | null {
  const start = parseMs(startedAt);
  const end = finishedAt ? parseMs(finishedAt) : (now ?? null);
  if (start === null || end === null || end < start) return null;
  return end - start;
}

export function formatBytes(size: number): string {
  if (!Number.isFinite(size) || size < 0) return "None";
  if (size < 1024) return `${Math.round(size)} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"] as const;
  let value = size / 1024;
  let unit: (typeof units)[number] = units[0];
  for (const candidate of units.slice(1)) {
    if (value < 1024) break;
    value /= 1024;
    unit = candidate;
  }
  return `${value >= 10 ? value.toFixed(0) : value.toFixed(1).replace(/\.0$/, "")} ${unit}`;
}

export function formatMemoryMib(mebibytes: number): string {
  return formatBytes(mebibytes * 1024 * 1024);
}

export function durationBetween(
  startedAt: string | null | undefined,
  finishedAt: string | null | undefined,
  now = Date.now(),
): string | null {
  const ms = elapsedMs(startedAt, finishedAt, now);
  return ms === null ? null : formatDuration(ms);
}

export function startupBetween(
  createdAt: string | null | undefined,
  startedAt: string | null | undefined,
): string | null {
  return startedAt ? durationBetween(createdAt, startedAt) : null;
}

function isTimestamp(value: string): boolean {
  return /^\d{4}-\d{2}-\d{2}T/.test(value);
}

export function formatCpu(millicores: number): string {
  return `${Number((millicores / 1000).toFixed(3))} CPU`;
}

export function formatCompute({
  cpu_millis,
  memory_bytes,
}: {
  cpu_millis: number;
  memory_bytes: number;
}): string {
  return `${formatCpu(cpu_millis)}, ${formatBytes(memory_bytes)}`;
}

export function formatShare(part: number, whole: number): string {
  return `${Math.round((part / whole) * 100)}%`;
}

export function resourceAllocation(
  request: number,
  limit: number | null | undefined,
  unit: string,
): string {
  if (!limit) return `${request} ${unit}`;
  return `${request} ${unit} (limit ${limit} ${unit})`;
}

const DISK_STATUS_LABELS: Record<Schemas["DiskStatus"], string> = {
  attached: "In use",
  saving: "Saving",
  detached: "Idle",
};

export function diskStatusLabel(status: Schemas["DiskStatus"]): string {
  return DISK_STATUS_LABELS[status];
}
