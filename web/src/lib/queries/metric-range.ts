import { stepsStart } from "@/lib/activity-window";
import type { Schemas } from "@/lib/api/client";

export type MetricRange = "1h" | "24h" | "7d";

export type TimeWindow = { start: string; end?: string };

export const METRIC_RANGES: readonly { key: MetricRange; label: string }[] = [
  { key: "1h", label: "1h" },
  { key: "24h", label: "24h" },
  { key: "7d", label: "7d" },
];

const STEPS: Record<MetricRange, { count: number; stepSeconds: number; refreshMs: number }> = {
  "1h": { count: 60, stepSeconds: 60, refreshMs: 15_000 },
  "24h": { count: 48, stepSeconds: 1_800, refreshMs: 60_000 },
  "7d": { count: 56, stepSeconds: 10_800, refreshMs: 300_000 },
};

const MINUTE_MS = 60_000;

const SAMPLES_SETTLE_MS = 15_000;

export const metricRefreshMs = (range: MetricRange) => STEPS[range].refreshMs;

export function metricWindow(range: MetricRange, now = Date.now()) {
  const { count, stepSeconds } = STEPS[range];
  const start = stepsStart(stepSeconds * 1000, count, now);
  return { start: new Date(start).toISOString(), step_seconds: stepSeconds };
}

export function wholeMinutes(start: string, end: string | undefined): TimeWindow {
  return {
    start: new Date(stepsStart(MINUTE_MS, 1, Date.parse(start))).toISOString(),
    end: end && new Date(stepsStart(MINUTE_MS, 0, Date.parse(end))).toISOString(),
  };
}

export function containerWindow(
  range: MetricRange,
  { created_at, stopped_at }: Pick<Schemas["Container"], "created_at" | "stopped_at">,
) {
  const last = stopped_at ? Date.parse(stopped_at) : Date.now();
  const oldest = Date.parse(metricWindow(range, last).start);
  const start = Math.max(oldest, Date.parse(created_at));
  const minutes = Math.ceil((last - start) / MINUTE_MS / STEPS[range].count);
  return {
    ...wholeMinutes(new Date(start).toISOString(), stopped_at),
    step_seconds: Math.max(minutes, 1) * 60,
  };
}

export function refetchUntilSettled(end: string) {
  return () => (Date.now() < Date.parse(end) + SAMPLES_SETTLE_MS ? 5_000 : false);
}
