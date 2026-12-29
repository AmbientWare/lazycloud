import { infiniteQueryOptions, mutationOptions, queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import { allPages } from "@/lib/queries/infinite-list";

import {
  LIVE_LIST_MAX_PAGES,
  nextListCursor,
  selectInfiniteList,
  type InfiniteListQueryData,
} from "./infinite-list";
import {
  containerWindow,
  metricRefreshMs,
  refetchUntilSettled,
  type MetricRange,
  type TimeWindow,
} from "./metric-range";
import {
  criticalLiveQueryMeta,
  type WorkloadRef,
  workspaceLiveQueryMeta,
  workspaceQueryKeys,
} from "./workspace-keys";

export function containersQueryOptions(
  workspace: string,
  workload: WorkloadRef & { id: string },
  { live = false, enabled }: { live?: boolean; enabled?: boolean } = {},
) {
  return infiniteQueryOptions({
    queryKey: workspaceQueryKeys.containers.list(workspace, workload, live),
    initialPageParam: "",
    queryFn: async ({ pageParam, signal }) => {
      const page = await ok(
        api.GET("/v1/workspaces/{workspace}/containers", {
          params: {
            path: { workspace },
            query: { workload_id: workload.id, live, limit: 100, cursor: pageParam || undefined },
          },
          signal,
        }),
      );
      return { data: page.containers, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
    maxPages: LIVE_LIST_MAX_PAGES,
    enabled,
    meta: criticalLiveQueryMeta,
  });
}

const LIVE_CONTAINER_PAGE = 1000;

async function allLiveContainers(workspace: string, workload_id?: string, signal?: AbortSignal) {
  return allPages(async (cursor) => {
    const page = await ok(
      api.GET("/v1/workspaces/{workspace}/containers", {
        params: {
          path: { workspace },
          query: { workload_id, live: true, limit: LIVE_CONTAINER_PAGE, cursor },
        },
        signal,
      }),
    );
    return { items: page.containers, next: page.next_cursor };
  });
}

export function liveContainersQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.live(workspace),
    queryFn: ({ signal }) => allLiveContainers(workspace, undefined, signal),
    meta: criticalLiveQueryMeta,
  });
}

export function workloadLiveContainersQueryOptions(workspace: string, workloadId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.ofWorkload(workspace, workloadId),
    queryFn: ({ signal }) => allLiveContainers(workspace, workloadId, signal),
    meta: criticalLiveQueryMeta,
  });
}

export function selectContainerList(
  data: InfiniteListQueryData<Schemas["Container"]> | undefined,
  hasNextPage: boolean | undefined,
) {
  return selectInfiniteList(data, hasNextPage, (container) => container.id);
}

export function containerQueryOptions(workspace: string, containerId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.detail(workspace, containerId),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/containers/{container}", {
          params: { path: { workspace, container: containerId } },
          signal,
        }),
      ),
    meta: criticalLiveQueryMeta,
  });
}

export function stopContainerMutationOptions(workspace: string, containerId: string) {
  return mutationOptions({
    mutationFn: () =>
      ok(
        api.POST("/v1/workspaces/{workspace}/containers/{container}/stop", {
          params: { path: { workspace, container: containerId } },
        }),
      ),
  });
}

export function containerMetricsQueryOptions(
  workspace: string,
  containerId: string,
  live: boolean,
  window: TimeWindow | null = null,
) {
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.metrics(workspace, containerId, window),
    queryFn: ({ signal }) => containerMetrics(workspace, containerId, window ?? undefined, signal),
    refetchInterval: live ? 5_000 : window?.end ? refetchUntilSettled(window.end) : false,
  });
}

export function containerRangeMetricsQueryOptions(
  workspace: string,
  container: Schemas["Container"],
  range: MetricRange,
) {
  const { id, stopped_at: stopped } = container;
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.metrics(workspace, id, { range, stopped }),
    queryFn: ({ signal }) =>
      containerMetrics(workspace, id, containerWindow(range, container), signal),
    refetchInterval: stopped ? refetchUntilSettled(stopped) : metricRefreshMs(range),
  });
}

function containerMetrics(
  workspace: string,
  container: string,
  query: (TimeWindow & { step_seconds?: number }) | undefined,
  signal: AbortSignal,
) {
  return ok(
    api.GET("/v1/workspaces/{workspace}/containers/{container}/metrics", {
      params: { path: { workspace, container }, query },
      signal,
    }),
  );
}

async function containerLifecycles(
  workspace: string,
  ids: string[],
  signal: AbortSignal,
): Promise<Schemas["ContainerLifecycle"][]> {
  const batches: string[][] = [];
  for (let index = 0; index < ids.length; index += 200) {
    batches.push(ids.slice(index, index + 200));
  }
  const pages = await Promise.all(
    batches.map((container_ids) =>
      ok(
        api.POST("/v1/workspaces/{workspace}/containers/lifecycles", {
          params: { path: { workspace } },
          body: { container_ids },
          signal,
        }),
      ),
    ),
  );
  return pages.flatMap((page) => page.lifecycles);
}

export function containerLifecycleQueryOptions(workspace: string, containerId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.lifecycle(workspace, containerId),
    queryFn: async ({ signal }): Promise<Schemas["ContainerLifecycle"] | null> =>
      (await containerLifecycles(workspace, [containerId], signal))[0] ?? null,
    meta: workspaceLiveQueryMeta(false),
  });
}

export function containerLifecyclesQueryOptions(
  workspace: string,
  rootTaskId: string,
  containerIds: string[],
  live: boolean,
) {
  const ids = [...new Set(containerIds)].sort();
  return queryOptions({
    queryKey: [...workspaceQueryKeys.tasks.callGraph(workspace, rootTaskId), "lifecycle", ids],
    queryFn: ({ signal }) => containerLifecycles(workspace, ids, signal),
    enabled: ids.length > 0,
    meta: workspaceLiveQueryMeta(false, live),
  });
}
