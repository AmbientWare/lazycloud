import { queryOptions } from "@tanstack/react-query";

import { listAppsPage } from "./apps";
import { listWorkloadsPage } from "./deployments";
import { listSandboxes } from "./sandboxes";
import { listTasks } from "./tasks";
import { workspaceQueryKeys } from "./workspace-keys";

const RESULT_LIMIT = 10;

export function appSearchQueryOptions(workspaceName: string, term: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.search(workspaceName, "apps", term),
    queryFn: async () =>
      (await listAppsPage(workspaceName, { limit: RESULT_LIMIT, search: term || undefined })).apps,
  });
}

export function workloadSearchQueryOptions(workspaceName: string, term: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.search(workspaceName, "workloads", term),
    queryFn: async () =>
      (await listWorkloadsPage(workspaceName, { limit: RESULT_LIMIT, search: term || undefined }))
        .workloads,
  });
}

export function taskSearchQueryOptions(workspaceName: string, term: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.search(workspaceName, "tasks", term),
    queryFn: async ({ signal }) =>
      (await listTasks(workspaceName, { search: term }, RESULT_LIMIT, "", signal)).data,
  });
}

export function sandboxSearchQueryOptions(workspaceName: string, term: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.search(workspaceName, "sandboxes", term),
    queryFn: ({ signal }) =>
      listSandboxes(workspaceName, { limit: RESULT_LIMIT, search: term || undefined }, signal),
  });
}
