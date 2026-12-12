import type { QueryKey } from "@tanstack/react-query";

import type { Schemas } from "@/lib/api/client";
import { accountQueryKeys, workspaceQueryKeys } from "@/lib/queries/workspace-keys";

export type WorkspaceInvalidationTarget = {
  queryKey: QueryKey;
  expensive?: boolean;
};

export function workspaceInvalidationTargets(
  workspace: string,
  change: Schemas["ResourceChange"],
): WorkspaceInvalidationTarget[] {
  const keys = workspaceQueryKeys;
  const grouped = change.resource_id === undefined;
  const taskId = change.task_id ?? (change.topic === "tasks" ? change.resource_id : undefined);
  const rootTaskId = change.root_task_id ?? taskId;
  const containerId =
    change.container_id ?? (change.topic === "containers" ? change.resource_id : undefined);
  const appSummaries = { queryKey: keys.apps.summaries(workspace), expensive: true };
  const workloadActivity = {
    queryKey: change.deployment_id
      ? keys.workloads.activity(workspace, change.deployment_id)
      : keys.workloads.activities(workspace),
    expensive: true,
  };

  switch (change.topic) {
    case "apps":
      return [{ queryKey: keys.apps.root(workspace) }];
    case "deployments":
      return [
        { queryKey: keys.workloads.root(workspace) },
        { queryKey: keys.apps.root(workspace) },
      ];
    case "tasks":
      return compact([
        { queryKey: keys.tasks.lists(workspace) },
        grouped
          ? { queryKey: keys.tasks.details(workspace) }
          : taskId && { queryKey: keys.tasks.detail(workspace, taskId) },
        grouped
          ? { queryKey: keys.tasks.callGraphs(workspace) }
          : rootTaskId && { queryKey: keys.tasks.callGraph(workspace, rootTaskId) },
        containerId && { queryKey: keys.containers.detail(workspace, containerId) },
        containerId && { queryKey: keys.containers.lifecycle(workspace, containerId) },
        { queryKey: keys.tasks.aggregates(workspace), expensive: true },
        appSummaries,
        { queryKey: keys.apps.activities(workspace), expensive: true },
        workloadActivity,
      ]);
    case "requests":
      return [{ queryKey: keys.requests.lists(workspace) }, workloadActivity];
    case "containers":
      return compact([
        { queryKey: keys.containers.lists(workspace) },
        grouped
          ? { queryKey: keys.containers.details(workspace) }
          : containerId && { queryKey: keys.containers.detail(workspace, containerId) },
        containerId && { queryKey: keys.containers.lifecycle(workspace, containerId) },
        taskId && { queryKey: keys.tasks.detail(workspace, taskId) },
        { queryKey: keys.tasks.callGraphs(workspace) },
        { queryKey: keys.workloads.lists(workspace) },
        { queryKey: keys.workloads.details(workspace) },
        { queryKey: keys.apps.details(workspace) },
        appSummaries,
        change.change === "created" && workloadActivity,
      ]);
    case "storage.secrets":
      return [{ queryKey: keys.storage.secrets(workspace) }];
    case "storage.disks":
      return [{ queryKey: keys.storage.disks(workspace) }];
    case "storage.volumes":
      return compact([
        { queryKey: keys.storage.volumes(workspace) },
        change.change === "deleted" && { queryKey: accountQueryKeys.usage.root(), expensive: true },
      ]);
    case "databases":
      return [{ queryKey: keys.databases.root(workspace) }];
    case "usage":
      return [{ queryKey: accountQueryKeys.usage.root(), expensive: true }];
    default:
      return [];
  }
}

function compact(
  targets: Array<WorkspaceInvalidationTarget | "" | false | undefined>,
): WorkspaceInvalidationTarget[] {
  return targets.filter((target): target is WorkspaceInvalidationTarget => Boolean(target));
}
