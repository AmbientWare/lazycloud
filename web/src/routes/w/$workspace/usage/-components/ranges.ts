import { HOUR_MS } from "@/lib/activity-window";
import type { Schemas } from "@/lib/api/client";
import { RANGE_LABELS } from "@/lib/format";
import { calendarMonthWindow, type UsageCostWindow } from "@/lib/queries/usage";

type UsageCostBucket = Schemas["UsageCostBucket"];

export const usageRangeKeys = ["24h", "7d", "30d", "month"] as const;
export type UsageRangeKey = (typeof usageRangeKeys)[number];

export type UsageRange = {
  key: UsageRangeKey;
  caption: string;
  window: UsageCostWindow;
  bucket: UsageCostBucket;
};

export const usageRangeOptions = usageRangeKeys.map((key) => ({
  key,
  label: RANGE_LABELS[key],
}));

function caption(key: UsageRangeKey): string {
  return key === "month" ? "this month" : `the last ${RANGE_LABELS[key]}`;
}

const DAY_MS = 24 * HOUR_MS;

export function usageRange(key: UsageRangeKey, at: Date): UsageRange {
  return { key, caption: caption(key), ...span(key, at) };
}

function span(key: UsageRangeKey, at: Date): { window: UsageCostWindow; bucket: UsageCostBucket } {
  const hour = startOfHour(at);
  const day = startOfDay(at);
  switch (key) {
    case "24h":
      return {
        window: { start: iso(hour - 23 * HOUR_MS), end: iso(hour + HOUR_MS) },
        bucket: "hour",
      };
    case "7d":
      return {
        window: { start: iso(day - 6 * DAY_MS), end: iso(day + DAY_MS) },
        bucket: "day",
      };
    case "30d":
      return {
        window: { start: iso(day - 29 * DAY_MS), end: iso(day + DAY_MS) },
        bucket: "day",
      };
    case "month":
      return {
        window: { start: calendarMonthWindow(at).start, end: iso(day + DAY_MS) },
        bucket: "day",
      };
  }
}

export function intervalLabel(startedAt: string, bucket: UsageCostBucket): string {
  const at = new Date(startedAt);
  if (Number.isNaN(at.getTime())) return startedAt;
  return (bucket === "hour" ? hourLabel : dayLabel).format(at);
}

const hourLabel = new Intl.DateTimeFormat(undefined, {
  timeZone: "UTC",
  hour: "2-digit",
  minute: "2-digit",
  hour12: false,
});

const dayLabel = new Intl.DateTimeFormat(undefined, {
  timeZone: "UTC",
  day: "numeric",
  month: "short",
});

function startOfHour(at: Date): number {
  return Date.UTC(at.getUTCFullYear(), at.getUTCMonth(), at.getUTCDate(), at.getUTCHours());
}

function startOfDay(at: Date): number {
  return Date.UTC(at.getUTCFullYear(), at.getUTCMonth(), at.getUTCDate());
}

function iso(milliseconds: number): string {
  return new Date(milliseconds).toISOString();
}
