export const HOUR_MS = 3_600_000;

export const ACTIVITY_HOURS = 24;

export function stepsStart(stepMs: number, count: number, now: number): number {
  return (Math.floor(now / stepMs) - count + 1) * stepMs;
}

export function activityHours(now = Date.now()): number[] {
  const start = stepsStart(HOUR_MS, ACTIVITY_HOURS, now);
  return Array.from({ length: ACTIVITY_HOURS }, (_, index) => start + index * HOUR_MS);
}

export function activityStart(now = Date.now()): string {
  return new Date(activityHours(now)[0]).toISOString();
}

export function activityHourIndex(timestamp: string, hours: readonly number[]): number {
  const time = Date.parse(timestamp);
  if (!Number.isFinite(time) || hours.length === 0) return -1;
  const index = Math.floor((time - hours[0]) / HOUR_MS);
  return index >= 0 && index < hours.length ? index : -1;
}
