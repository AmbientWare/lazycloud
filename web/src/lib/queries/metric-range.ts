import { HOUR_MS } from "@/lib/activity-window";

export type MetricRange = "1h" | "24h" | "7d";

export type TimeWindow = { start: string; end?: string };

export const METRIC_RANGES: readonly { key: MetricRange; label: string }[] = [
  { key: "1h", label: "1h" },
  { key: "24h", label: "24h" },
  { key: "7d", label: "7d" },
];

const STEPS: Record<MetricRange, { hours: number; stepSeconds: number; refreshMs: number }> = {
  "1h": { hours: 1, stepSeconds: 60, refreshMs: 15_000 },
  "24h": { hours: 24, stepSeconds: 900, refreshMs: 60_000 },
  "7d": { hours: 168, stepSeconds: 7_200, refreshMs: 300_000 },
};

export const metricRefreshMs = (range: MetricRange) => STEPS[range].refreshMs;

/** A whole number of steps ending with the current one, so every chart of a range lines up. */
export function metricWindow(range: MetricRange, now = Date.now()) {
  const { hours, stepSeconds } = STEPS[range];
  const stepMs = stepSeconds * 1000;
  const start = Math.floor(now / stepMs) * stepMs - hours * HOUR_MS + stepMs;
  return { start: new Date(start).toISOString(), step_seconds: stepSeconds };
}
