import type { Schemas } from "@/lib/api/client";

export function workloadRouteParams(workspace: string, workload: Schemas["WorkloadRef"]) {
  return { workspace, app: workload.app, kind: workload.kind, name: workload.name };
}
