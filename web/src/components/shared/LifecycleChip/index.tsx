import { Badge, type BadgeTone } from "@/components/ui/badge";
import type { Schemas } from "@/lib/api/client";
import { humanize } from "@/lib/format";
import { capacityBadge } from "@/lib/machine-lifecycle";

type MachineLifecycle = Schemas["MachineLifecycle"];

const tones: Record<MachineLifecycle, BadgeTone> = {
  requested: "warning",
  provisioning: "warning",
  booting: "warning",
  joining: "warning",
  ready: "success",
  offline: "danger",
  draining: "muted",
  preparing: "muted",
  stopping: "muted",
  stopped: "muted",
  resuming: "warning",
  terminating: "muted",
  deleted: "muted",
  failed: "danger",
};

export function LifecycleChip({ lifecycle }: { lifecycle: MachineLifecycle }) {
  return (
    <Badge tone={tones[lifecycle]} className="gap-1.5">
      {lifecycle === "ready" ? (
        <span className="pulse-live size-1.5 rounded-full bg-current" aria-hidden="true" />
      ) : null}
      {humanize(lifecycle)}
    </Badge>
  );
}

export function CapacityBadge({ capacityState }: { capacityState: Schemas["CapacityState"] }) {
  const badge = capacityBadge(capacityState);
  if (!badge) return null;
  return <Badge tone={badge.tone}>{badge.label}</Badge>;
}
