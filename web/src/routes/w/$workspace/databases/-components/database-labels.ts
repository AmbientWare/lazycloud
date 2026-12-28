import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatShare } from "@/lib/format";
import { formatWholeDollars } from "@/lib/money";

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
    case "waiting_for_volume":
      return "Waiting for the disk";
    case "previous_container_not_stopping":
      return "Waiting for the last container to stop";
    case "volume_lost":
      return "Disk lost";
    case "volume_failed":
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

type SizePrices = Pick<
  Schemas["DatabaseSize"],
  "monthly_nanos" | "high_availability_monthly_nanos"
>;

export function monthlyPrice(size: SizePrices, highAvailability: boolean): string {
  return formatWholeDollars(
    highAvailability ? size.high_availability_monthly_nanos : size.monthly_nanos,
  );
}

export function standbyMonthlyPrice(size: SizePrices): string {
  return formatWholeDollars(size.high_availability_monthly_nanos - size.monthly_nanos);
}

export function standbyRateShare(size: SizePrices): string {
  return formatShare(size.high_availability_monthly_nanos - size.monthly_nanos, size.monthly_nanos);
}

export function diskUsageLabel(volume: Schemas["DatabaseVolume"]): string {
  return volume.used_bytes === undefined
    ? `${volume.size_gib} GiB`
    : `${formatBytes(volume.used_bytes).replace(/ GiB$/, "")} of ${volume.size_gib} GiB used`;
}

export function diskLabel(volume: Schemas["DatabaseVolume"]): string {
  const parts = [diskUsageLabel(volume)];
  if (volume.target_gib > volume.size_gib) parts.push(`growing to ${volume.target_gib} GiB`);
  if (volume.auto_grow_limit_gib !== undefined) {
    parts.push(`auto grows to ${volume.auto_grow_limit_gib} GiB`);
  }
  return parts.join(", ");
}
