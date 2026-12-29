import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query";

import { api, notFound, ok, type Schemas } from "@/lib/api/client";
import type { operations } from "@/lib/api/generated/openapi";

import {
  allPages,
  nextListCursor,
  selectInfiniteList,
  type InfiniteListQueryData,
} from "./infinite-list";
import { metricRefreshMs, metricWindow, type MetricRange } from "./metric-range";
import {
  criticalLiveQueryMeta,
  type WorkloadRef,
  workspaceLiveQueryMeta,
  workspaceQueryKeys,
} from "./workspace-keys";

export function listWorkloadsPage(
  workspace: string,
  query: operations["listWorkloads"]["parameters"]["query"],
): Promise<Schemas["WorkloadPage"]> {
  return ok(
    api.GET("/v1/workspaces/{workspace}/workloads", { params: { path: { workspace }, query } }),
  );
}

export function listWorkloads(workspace: string, app?: string): Promise<Schemas["Workload"][]> {
  return allPages(async (cursor) => {
    const page = await listWorkloadsPage(workspace, { app, limit: 1000, cursor });
    return { items: page.workloads, next: page.next_cursor };
  });
}

export function workloadsQueryOptions(workspace: string, app?: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.workloads.list(workspace, app ?? null),
    queryFn: async () => newestFirst(await listWorkloads(workspace, app)),
    meta: criticalLiveQueryMeta,
  });
}

export function deployedAt(workload: Schemas["Workload"]): string {
  return workload.deployed_at ?? workload.created_at;
}

export function newestFirst(workloads: Schemas["Workload"][]): Schemas["Workload"][] {
  return [...workloads].sort((left, right) => deployedAt(right).localeCompare(deployedAt(left)));
}

export function workloadRunning(workload: Schemas["Workload"]): boolean {
  return workload.state === "active";
}

const WORKLOAD_KINDS = {
  function: true,
  endpoint: true,
  web: true,
  pod: true,
  sandbox: true,
} satisfies Record<Schemas["WorkloadKind"], true>;

export function isWorkloadKind(kind: string): kind is Schemas["WorkloadKind"] {
  return Object.hasOwn(WORKLOAD_KINDS, kind);
}

const workloadPath = (workspace: string, { app, kind, name }: WorkloadRef) => ({
  workspace,
  app,
  kind,
  name,
});

export function workloadQueryOptions(workspace: string, workload: WorkloadRef) {
  return queryOptions({
    queryKey: workspaceQueryKeys.workloads.detail(workspace, workload),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}", {
          params: { path: workloadPath(workspace, workload) },
          signal,
        }),
      ),
    retry: (failures, error) => !notFound(error) && failures < 2,
    meta: criticalLiveQueryMeta,
  });
}

export function invokeUrl(workspace: string, { workload, http }: Schemas["WorkloadDetail"]) {
  if (http) return http.url;
  const [ws, app, name] = [workspace, workload.app, workload.name].map(encodeURIComponent);
  return `${window.location.origin}/v1/workspaces/${ws}/apps/${app}/workloads/function/${name}/invoke`;
}

export function pageUrl({
  workload,
  release: { spec },
  http,
}: Schemas["WorkloadDetail"]): string | undefined {
  switch (workload.kind) {
    case "web":
      return http?.url;
    case "endpoint":
      return spec.http?.kind !== "realtime" && (spec.http?.methods ?? ["GET"]).includes("GET")
        ? http?.url
        : undefined;
    case "pod":
      return Object.keys(spec.pod?.ports ?? {}).length === 1 && !spec.pod?.tcp
        ? workload.url
        : undefined;
    default:
      return undefined;
  }
}

export function versionsInfiniteQueryOptions(workspace: string, workload: WorkloadRef) {
  return infiniteQueryOptions({
    queryKey: workspaceQueryKeys.workloads.versions(workspace, workload),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/versions", {
          params: {
            path: workloadPath(workspace, workload),
            query: { limit: 100, cursor: pageParam || undefined },
          },
        }),
      );
      return { data: page.versions, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
    meta: criticalLiveQueryMeta,
  });
}

export function selectVersionList(
  data: InfiniteListQueryData<Schemas["Version"]> | undefined,
  hasNextPage: boolean | undefined,
) {
  return selectInfiniteList(data, hasNextPage, (version) => String(version.version));
}

export function performanceQueryOptions(
  workspace: string,
  workload: Schemas["Workload"],
  range: MetricRange,
) {
  return queryOptions({
    queryKey: workspaceQueryKeys.workloads.performance(workspace, workload.id, range),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/performance", {
          params: { path: workloadPath(workspace, workload), query: metricWindow(range) },
          signal,
        }),
      ),
    refetchInterval: metricRefreshMs(range),
    meta: criticalLiveQueryMeta,
  });
}

export function workloadMetricsQueryOptions(
  workspace: string,
  workload: Schemas["Workload"],
  range: MetricRange,
) {
  return queryOptions({
    queryKey: workspaceQueryKeys.workloads.metrics(workspace, workload.id, range),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/metrics", {
          params: { path: workloadPath(workspace, workload), query: metricWindow(range) },
          signal,
        }),
      ),
    refetchInterval: metricRefreshMs(range),
  });
}

export function startWorkloadMutationOptions(
  workspace: string,
  workload: WorkloadRef,
  version?: number,
) {
  return {
    mutationFn: () =>
      ok(
        api.POST("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/start", {
          params: { path: workloadPath(workspace, workload) },
          body: version === undefined ? {} : { version },
        }),
      ),
  };
}

export function stopWorkloadMutationOptions(workspace: string, workload: WorkloadRef) {
  return {
    mutationFn: () =>
      ok(
        api.POST("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/stop", {
          params: { path: workloadPath(workspace, workload) },
        }),
      ),
  };
}

export function deleteWorkloadMutationOptions(workspace: string, workload: WorkloadRef) {
  return {
    mutationFn: () =>
      ok(
        api.DELETE("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}", {
          params: { path: workloadPath(workspace, workload) },
        }),
      ),
  };
}

export function scaleWorkloadMutationOptions(workspace: string, workload: WorkloadRef) {
  return {
    mutationFn: (containers: number) =>
      ok(
        api.POST("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/scale", {
          params: { path: workloadPath(workspace, workload) },
          body: { containers },
        }),
      ),
  };
}

export const SETTLED_DEVBOX_PHASES = new Set<Schemas["DevboxPhase"]>([
  "running",
  "stopped",
  "failed",
]);
const SETTLED_DEVBOX_REFRESH_MS = 15_000;
const CHANGING_DEVBOX_REFRESH_MS = 3_000;

type DevboxRef = Pick<WorkloadRef, "app" | "name">;

const devboxPath = (workspace: string, { app, name }: DevboxRef) => ({ workspace, app, name });

export function devboxQueryOptions(
  workspace: string,
  devbox: DevboxRef,
  { awaitingChange = false }: { awaitingChange?: boolean } = {},
) {
  return queryOptions({
    queryKey: workspaceQueryKeys.workloads.devbox(workspace, devbox),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/apps/{app}/workloads/pod/{name}/devbox", {
          params: { path: devboxPath(workspace, devbox) },
          signal,
        }),
      ),
    refetchInterval: (query) =>
      !awaitingChange && query.state.data && SETTLED_DEVBOX_PHASES.has(query.state.data.phase)
        ? SETTLED_DEVBOX_REFRESH_MS
        : CHANGING_DEVBOX_REFRESH_MS,
    meta: workspaceLiveQueryMeta(false),
  });
}

export function startDevboxMutationOptions(workspace: string, devbox: DevboxRef) {
  return {
    mutationFn: () =>
      ok(
        api.POST("/v1/workspaces/{workspace}/apps/{app}/workloads/pod/{name}/devbox/start", {
          params: { path: devboxPath(workspace, devbox) },
        }),
      ),
  };
}

export function stopDevboxMutationOptions(workspace: string, devbox: DevboxRef) {
  return {
    mutationFn: () =>
      ok(
        api.POST("/v1/workspaces/{workspace}/apps/{app}/workloads/pod/{name}/devbox/stop", {
          params: { path: devboxPath(workspace, devbox) },
        }),
      ),
  };
}
