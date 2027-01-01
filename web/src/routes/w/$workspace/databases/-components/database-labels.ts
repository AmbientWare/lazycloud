import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatShare } from "@/lib/format";
import { formatMonthlyNanos } from "@/lib/money";

const ENGINE_LABELS: Record<Schemas["DatabaseEngine"], string> = {
  postgres: "Postgres",
  valkey: "Valkey",
};

export function statusReasonLabel(reason: Schemas["DatabaseStatusReason"]): string {
  switch (reason) {
    case "waiting_for_host":
      return "Waiting for a machine";
    case "host_failed":
      return "Machine failed to start";
    case "waiting_for_disk":
      return "Waiting for the disk";
    case "previous_container_not_stopping":
      return "Waiting for the last container to stop";
    case "disk_lost":
      return "Disk lost";
    case "disk_failed":
      return "Disk failed";
    case "start_failed":
      return "Start failed";
    case "restoring":
      return "Restoring the backup";
    case "payment_required":
      return "Payment required";
    case "container_limit":
      return "At the plan's container limit";
    case "resizing":
      return "Resizing";
    case "engine_unsupported":
      return "Engine version no longer run";
    case "upgrading":
      return "Upgrading";
    default: {
      const _exhaustive: never = reason;
      return _exhaustive;
    }
  }
}

export function engineLabel({
  engine,
  major_version,
}: Pick<Schemas["Database"], "engine" | "major_version">): string {
  return `${ENGINE_LABELS[engine]} ${major_version}`;
}

export function newerVersion(
  database: Pick<Schemas["Database"], "engine" | "major_version">,
  offered: Schemas["DatabaseEngineOption"][],
): number | undefined {
  const versions = offered
    .filter(({ engine }) => engine === database.engine)
    .map(({ major_version }) => major_version);
  const newest = Math.max(...versions);
  return newest > database.major_version ? newest : undefined;
}

type SizePrices = Pick<
  Schemas["DatabaseSize"],
  "monthly_nanos" | "high_availability_monthly_nanos"
>;

export function monthlyPrice(size: SizePrices, highAvailability: boolean): string {
  return formatMonthlyNanos(
    highAvailability ? size.high_availability_monthly_nanos : size.monthly_nanos,
  );
}

export function standbyMonthlyPrice(size: SizePrices): string {
  return formatMonthlyNanos(size.high_availability_monthly_nanos - size.monthly_nanos);
}

export function standbyRateShare(size: SizePrices): string {
  return formatShare(size.high_availability_monthly_nanos - size.monthly_nanos, size.monthly_nanos);
}

export function diskUsageLabel(disk: Schemas["DatabaseDisk"]): string {
  return disk.used_bytes === undefined
    ? `${disk.size_gib} GiB`
    : `${formatBytes(disk.used_bytes).replace(/ GiB$/, "")} of ${disk.size_gib} GiB used`;
}

export function diskLabel(disk: Schemas["DatabaseDisk"]): string {
  const parts = [diskUsageLabel(disk)];
  if (disk.target_gib > disk.size_gib) parts.push(`growing to ${disk.target_gib} GiB`);
  if (disk.auto_grow_limit_gib !== undefined) {
    parts.push(`auto grows to ${disk.auto_grow_limit_gib} GiB`);
  }
  return parts.join(", ");
}
