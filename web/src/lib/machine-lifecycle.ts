import type { Schemas } from "@/lib/api/client";

import type { BadgeTone } from "@/components/ui/badge";

export function capacityBadge({
  lifecycle,
  connected,
  capacityState,
}: {
  lifecycle: Schemas["MachineLifecycle"];
  connected: boolean;
  capacityState: Schemas["CapacityState"];
}): { label: string; tone: BadgeTone } | null {
  if (lifecycle === "ready" && !connected) return { label: "Offline", tone: "danger" };
  switch (capacityState) {
    case "available":
      return null;
    case "preempting":
      return { label: "Preempting", tone: "danger" };
    case "draining":
      return { label: "Draining", tone: "muted" };
    case "cordoned":
      return { label: "Cordoned", tone: "muted" };
  }
}
