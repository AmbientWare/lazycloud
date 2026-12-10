import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatCpu } from "@/lib/format";
import { formatCostNanos } from "@/lib/money";

const ENGINE_LABELS: Record<Schemas["DatabaseEngine"], string> = {
  postgres: "Postgres",
  valkey: "Valkey",
};

export function statusReasonLabel(reason: Schemas["DatabaseStatusReason"]): string {
  switch (reason) {
    case "waiting_for_host":
      return "Waiting for a host";
    case "host_failed":
      return "Host launch failed";
    case "waiting_for_volume":
      return "Waiting for the disk";
    case "previous_container_not_stopping":
      return "Waiting for the last run to stop";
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

export function computeLabel({
  cpu_millis,
  memory_bytes,
}: Pick<Schemas["DatabaseSize"], "cpu_millis" | "memory_bytes">): string {
  return `${formatCpu(cpu_millis)}, ${formatBytes(memory_bytes)}`;
}

type SizePrices = Pick<
  Schemas["DatabaseSize"],
  "monthly_nanos" | "high_availability_monthly_nanos"
>;

export function monthlyLabel(size: SizePrices, highAvailability: boolean): string {
  const nanos = highAvailability ? size.high_availability_monthly_nanos : size.monthly_nanos;
  return `About ${formatCostNanos(nanos)} a month`;
}

export function standbyMonthlyLabel(size: SizePrices): string {
  return formatCostNanos(size.high_availability_monthly_nanos - size.monthly_nanos);
}

export function diskLabel(volume: Schemas["DatabaseVolume"]): string {
  return volume.target_gib > volume.size_gib
    ? `${volume.size_gib} GiB, growing to ${volume.target_gib} GiB`
    : `${volume.size_gib} GiB`;
}
