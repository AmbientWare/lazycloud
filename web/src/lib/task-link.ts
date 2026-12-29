import { linkOptions } from "@tanstack/react-router";

import type { Schemas } from "@/lib/api/client";

/** Where a task or request is shown: beside its workload. */
export function taskLink(
  workspace: string,
  task: { id: string; app: string; kind: Schemas["WorkloadKind"]; name: string },
) {
  return linkOptions({
    to: "/w/$workspace/apps/$app/workloads/$kind/$name/tasks/$taskId",
    params: { workspace, app: task.app, kind: task.kind, name: task.name, taskId: task.id },
  });
}
