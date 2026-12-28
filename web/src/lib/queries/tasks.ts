import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query";

import { HOUR_MS } from "@/lib/activity-window";
import { api, ok, type Schemas } from "@/lib/api/client";
import type { operations } from "@/lib/api/generated/openapi";

import {
  LIVE_LIST_MAX_PAGES,
  nextListCursor,
  selectInfiniteList,
  LIST_PAGE_SIZE,
} from "./infinite-list";
import {
  criticalLiveQueryMeta,
  workspaceLiveQueryMeta,
  workspaceQueryKeys,
} from "./workspace-keys";

export type TaskRow = Schemas["Task"] | Schemas["HttpRequest"];

export function isRequest(row: TaskRow): row is Schemas["HttpRequest"] {
  return "method" in row;
}

export function servesRequests(kind: string): boolean {
  return kind === "endpoint" || kind === "web";
}

export function taskFinished(status: Schemas["TaskStatus"]): boolean {
  return status === "succeeded" || status === "failed" || status === "cancelled";
}

function requestStatus(request: Schemas["HttpRequest"]): Schemas["TaskStatus"] {
  if (request.status === 499) return "cancelled";
  return request.status >= 500 ? "failed" : "succeeded";
}

export function failureText(failure: Schemas["TaskFailure"]): string {
  if (failure.traceback) return failure.traceback.trimEnd();
  return failure.type ? `${failure.type}: ${failure.message}` : failure.message;
}

export function rowFacts(row: TaskRow) {
  if (!isRequest(row)) {
    return {
      name: row.function,
      kind: "function" as Schemas["WorkloadKind"],
      status: row.status,
      createdAt: row.created_at,
      startedAt: row.started_at,
      finishedAt: row.finished_at,
    };
  }
  return {
    name: row.name,
    kind: row.kind,
    status: requestStatus(row),
    createdAt: row.started_at,
    startedAt: row.started_at,
    finishedAt: new Date(Date.parse(row.started_at) + row.duration_ms).toISOString(),
  };
}

const taskPath = (workspace: string, task: string) => ({
  params: { path: { workspace, task } },
});

export function rerunTask(workspace: string, taskId: string): Promise<Schemas["Task"]> {
  return ok(api.POST("/v1/workspaces/{workspace}/tasks/{task}/rerun", taskPath(workspace, taskId)));
}

export function cancelTask(workspace: string, taskId: string): Promise<Schemas["Task"]> {
  return ok(
    api.POST("/v1/workspaces/{workspace}/tasks/{task}/cancel", taskPath(workspace, taskId)),
  );
}

type TaskListQuery = NonNullable<operations["listTasks"]["parameters"]["query"]>;

type TaskFilter = Omit<TaskListQuery, "limit" | "cursor">;

export async function listTasks(
  workspace: string,
  filter: TaskFilter,
  limit: number,
  cursor: string,
  signal: AbortSignal,
): Promise<{ data: Schemas["Task"][]; next: string }> {
  const fn = filter.app ? filter.function : undefined;
  const query: TaskListQuery = {
    ...filter,
    function: fn,
    version: fn ? filter.version : undefined,
    search: filter.search?.slice(0, 100) || undefined,
    root_only: filter.root_only || undefined,
    limit,
    cursor: cursor || undefined,
  };
  const page = await ok(
    api.GET("/v1/workspaces/{workspace}/tasks", {
      params: { path: { workspace }, query },
      signal,
    }),
  );
  return { data: page.tasks, next: page.next_cursor ?? "" };
}

function taskListKey(
  workspace: string,
  filter: TaskFilter,
  limit: number,
  mode: "page" | "infinite",
) {
  return workspaceQueryKeys.tasks.list(workspace, {
    mode,
    limit,
    app: filter.app ?? null,
    function: filter.function ?? null,
    status: filter.status ?? null,
    version: filter.version ?? null,
    search: filter.search || null,
    rootOnly: filter.root_only ?? false,
  });
}

export function tasksQueryOptions(
  workspace: string,
  filter: TaskFilter = {},
  limit = LIST_PAGE_SIZE,
) {
  return queryOptions({
    queryKey: taskListKey(workspace, filter, limit, "page"),
    queryFn: async ({ signal }) => (await listTasks(workspace, filter, limit, "", signal)).data,
    meta: criticalLiveQueryMeta,
  });
}

export function tasksInfiniteQueryOptions(
  workspace: string,
  filter: TaskFilter = {},
  limit = LIST_PAGE_SIZE,
) {
  return infiniteQueryOptions({
    queryKey: taskListKey(workspace, filter, limit, "infinite"),
    initialPageParam: "",
    queryFn: ({ pageParam, signal }) => listTasks(workspace, filter, limit, pageParam, signal),
    getNextPageParam: nextListCursor,
    maxPages: LIVE_LIST_MAX_PAGES,
    meta: criticalLiveQueryMeta,
  });
}

export function selectTaskList(
  data: { pages: readonly { data: readonly Schemas["Task"][]; next: string }[] } | undefined,
  hasNextPage: boolean | undefined,
) {
  return selectInfiniteList(data, hasNextPage, (task) => task.id);
}

export function requestsQueryOptions(workspace: string, app: string, name: string, limit = 50) {
  return queryOptions({
    queryKey: workspaceQueryKeys.requests.list(workspace, app, name, limit),
    queryFn: async ({ signal }) =>
      (
        await ok(
          api.GET("/v1/workspaces/{workspace}/apps/{app}/requests", {
            params: { path: { workspace, app }, query: { name, limit } },
            signal,
          }),
        )
      ).requests,
    meta: criticalLiveQueryMeta,
  });
}

type TaskDetail = {
  task: Schemas["Task"];
  result: Schemas["Payload"] | null;
};

export function taskQueryOptions(workspace: string, taskId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.tasks.detail(workspace, taskId),
    queryFn: async ({ client, queryKey, signal }): Promise<TaskDetail> => {
      const known = client.getQueryData<TaskDetail>(queryKey);
      const task = await ok(
        api.GET("/v1/workspaces/{workspace}/tasks/{task}", {
          params: {
            path: { workspace, task: taskId },
            query: { wait_seconds: known?.task.status === "running" ? 25 : 0 },
          },
          signal,
        }),
      );
      const result =
        task.status === "succeeded"
          ? await ok(
              api.GET("/v1/workspaces/{workspace}/tasks/{task}/result", {
                ...taskPath(workspace, taskId),
                signal,
              }),
            )
          : null;
      return { task, result };
    },
    refetchInterval: (query) => (query.state.data?.task.status === "running" ? 1_000 : false),
    retry: false,
    meta: workspaceLiveQueryMeta(true, true, false),
  });
}

export function requestQueryOptions(workspace: string, requestId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.requests.detail(workspace, requestId),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/requests/{http_request}", {
          params: { path: { workspace, http_request: requestId } },
          signal,
        }),
      ),
    retry: false,
    meta: workspaceLiveQueryMeta(false),
  });
}

export type CallGraphNode = Schemas["CallGraphNode"] & { children: CallGraphNode[] };

export function callGraphQueryOptions(workspace: string, rootTaskId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.tasks.callGraph(workspace, rootTaskId),
    queryFn: async ({ signal }): Promise<CallGraphNode[]> => {
      const graph = await ok(
        api.GET("/v1/workspaces/{workspace}/tasks/{task}/call-graph", {
          ...taskPath(workspace, rootTaskId),
          signal,
        }),
      );
      const nodes = new Map<string, CallGraphNode>();
      const roots: CallGraphNode[] = [];
      for (const node of graph.nodes) {
        const tree: CallGraphNode = { ...node, children: [] };
        nodes.set(node.task_id, tree);
        const parent = node.parent_task_id ? nodes.get(node.parent_task_id) : undefined;
        if (parent) parent.children.push(tree);
        else roots.push(tree);
      }
      return roots;
    },
    meta: criticalLiveQueryMeta,
  });
}

export function taskMetricsQueryOptions(
  workspace: string,
  hours = 24,
  { app, function: fn }: Pick<TaskFilter, "app" | "function"> = {},
) {
  return queryOptions({
    queryKey: workspaceQueryKeys.tasks.metrics(workspace, hours, app ?? null, fn ?? null),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/metrics/tasks", {
          params: {
            path: { workspace },
            query: {
              start: new Date(Date.now() - hours * HOUR_MS).toISOString(),
              app,
              function: fn,
            },
          },
          signal,
        }),
      ),
    meta: criticalLiveQueryMeta,
  });
}
