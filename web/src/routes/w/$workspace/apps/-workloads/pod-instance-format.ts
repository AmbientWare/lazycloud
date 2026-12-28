import type { Schemas } from "@/lib/api/client";
import { durationBetween } from "@/lib/format";

export function podInstancePlacement(container: Schemas["Container"]): string {
  if (container.machine) return `Machine ${container.machine}`;
  return container.state === "pending" ? "Scheduling" : "Not reported";
}

export function podInstanceUptime(container: Schemas["Container"], now = Date.now()): string {
  return durationBetween(container.ready_at, container.stopped_at, now) ?? "-";
}
