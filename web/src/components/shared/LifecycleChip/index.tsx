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
  draining: "muted",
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

export function CapacityBadge(props: Parameters<typeof capacityBadge>[0]) {
  const badge = capacityBadge(props);
  if (!badge) return null;
  return <Badge tone={badge.tone}>{badge.label}</Badge>;
}
