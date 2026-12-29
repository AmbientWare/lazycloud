import type { Schemas } from "@/lib/api/client";

import type { UsageCostFilter, UsageCostWindow } from "./usage";
import type { LogSource } from "@/lib/api/logs";

import type { AccountActivityRange } from "./account-metrics";
import type { CollectionKind } from "./collections";
import type { MetricRange, TimeWindow } from "./metric-range";

export type WorkloadRef = Pick<Schemas["Workload"], "app" | "kind" | "name">;

type TaskListKeyParts = {
  mode: "page" | "infinite";
  limit: number;
  app: string | null;
  function: string | null;
  status: Schemas["TaskStatus"] | null;
  version: number | null;
  search: string | null;
  rootOnly: boolean;
};

type AccountActivityKeyParts = {
  measure: Schemas["ActivityMeasure"];
  range: AccountActivityRange;
  limit: number;
};

type AccountCostKeyParts = UsageCostWindow &
  UsageCostFilter & { groupBy: Schemas["UsageCostGroup"] };

type AccountCostSeriesKeyParts = UsageCostWindow &
  UsageCostFilter & { bucket: Schemas["UsageCostBucket"] };

const workspaceRoot = (workspaceId: string) => ["workspace", workspaceId] as const;

const workloadKey = (workspace: string, { app, kind, name }: WorkloadRef) =>
  [...workspaceRoot(workspace), "workloads", "detail", app, kind, name] as const;

export const workspaceQueryKeys = {
  root: workspaceRoot,
  apps: {
    root: (workspace: string) => [...workspaceRoot(workspace), "apps"] as const,
    list: (workspace: string) => [...workspaceRoot(workspace), "apps", "list"] as const,
    summaries: (workspace: string) => [...workspaceRoot(workspace), "apps", "summaries"] as const,
    detail: (workspace: string, app: string) =>
      [...workspaceRoot(workspace), "apps", "detail", app] as const,
    details: (workspace: string) => [...workspaceRoot(workspace), "apps", "detail"] as const,
    activities: (workspace: string) => [...workspaceRoot(workspace), "apps", "activity"] as const,
    activity: (workspace: string, app: string) =>
      [...workspaceRoot(workspace), "apps", "activity", app] as const,
  },
  search: (
    workspaceName: string,
    group: "apps" | "workloads" | "tasks" | "sandboxes",
    term: string,
  ) => [...workspaceRoot(workspaceName), "search", group, term] as const,
  members: (workspaceId: string) => [...workspaceRoot(workspaceId), "members"] as const,
  invitations: (workspaceId: string) => [...workspaceRoot(workspaceId), "invitations"] as const,
  workloads: {
    root: (workspace: string) => [...workspaceRoot(workspace), "workloads"] as const,
    lists: (workspace: string) => [...workspaceRoot(workspace), "workloads", "list"] as const,
    list: (workspace: string, app: string | null) =>
      [...workspaceRoot(workspace), "workloads", "list", { app }] as const,
    details: (workspace: string) => [...workspaceRoot(workspace), "workloads", "detail"] as const,
    detail: workloadKey,
    devbox: (workspace: string, { app, name }: Pick<WorkloadRef, "app" | "name">) =>
      [...workloadKey(workspace, { app, kind: "pod", name }), "devbox"] as const,
    versions: (workspace: string, { app, kind, name }: WorkloadRef) =>
      [...workspaceRoot(workspace), "workloads", "versions", app, kind, name] as const,
    activities: (workspace: string) =>
      [...workspaceRoot(workspace), "workloads", "activity"] as const,
    activity: (workspace: string, workloadId: string) =>
      [...workspaceRoot(workspace), "workloads", "activity", workloadId] as const,
    performance: (workspace: string, workloadId: string, range: MetricRange) =>
      [
        ...workspaceRoot(workspace),
        "workloads",
        "activity",
        workloadId,
        "performance",
        range,
      ] as const,
    metrics: (workspace: string, workloadId: string, range: MetricRange) =>
      [...workspaceRoot(workspace), "workloads", "metrics", workloadId, range] as const,
  },
  tasks: {
    root: (workspace: string) => [...workspaceRoot(workspace), "tasks"] as const,
    lists: (workspace: string) => [...workspaceRoot(workspace), "tasks", "list"] as const,
    list: (workspace: string, options: TaskListKeyParts) =>
      [...workspaceRoot(workspace), "tasks", "list", options] as const,
    details: (workspace: string) => [...workspaceRoot(workspace), "tasks", "detail"] as const,
    detail: (workspace: string, taskId: string) =>
      [...workspaceRoot(workspace), "tasks", "detail", taskId] as const,
    callGraphs: (workspace: string) =>
      [...workspaceRoot(workspace), "tasks", "call-graph"] as const,
    callGraph: (workspace: string, rootTaskId: string) =>
      [...workspaceRoot(workspace), "tasks", "call-graph", rootTaskId] as const,
    aggregates: (workspace: string) => [...workspaceRoot(workspace), "tasks", "aggregate"] as const,
    metrics: (workspace: string, hours: number, app: string | null, fn: string | null) =>
      [...workspaceRoot(workspace), "tasks", "aggregate", "metrics", hours, app, fn] as const,
  },
  requests: {
    lists: (workspace: string) => [...workspaceRoot(workspace), "requests", "list"] as const,
    list: (workspace: string, app: string, name: string, limit: number) =>
      [...workspaceRoot(workspace), "requests", "list", { app, name, limit }] as const,
    detail: (workspace: string, requestId: string) =>
      [...workspaceRoot(workspace), "requests", "detail", requestId] as const,
  },
  containers: {
    root: (workspace: string) => [...workspaceRoot(workspace), "containers"] as const,
    lists: (workspace: string) => [...workspaceRoot(workspace), "containers", "list"] as const,
    list: (workspace: string, { app, kind, name }: WorkloadRef, live: boolean) =>
      [...workspaceRoot(workspace), "containers", "list", { app, kind, name, live }] as const,
    live: (workspace: string) =>
      [...workspaceRoot(workspace), "containers", "list", "live"] as const,
    details: (workspace: string) => [...workspaceRoot(workspace), "containers", "detail"] as const,
    detail: (workspace: string, containerId: string) =>
      [...workspaceRoot(workspace), "containers", "detail", containerId] as const,
    lifecycle: (workspace: string, containerId: string) =>
      [...workspaceRoot(workspace), "containers", "lifecycle", containerId] as const,
    ofWorkload: (workspace: string, workloadId: string) =>
      [...workspaceRoot(workspace), "containers", "list", "workload", workloadId] as const,
    metrics: (
      workspace: string,
      containerId: string,
      window: TimeWindow | { range: MetricRange; stopped: string | undefined } | null,
    ) => [...workspaceRoot(workspace), "containers", "metrics", containerId, window] as const,
    files: (workspace: string, containerId: string, path?: string) =>
      [
        ...workspaceRoot(workspace),
        "containers",
        "files",
        containerId,
        ...(path ? [path] : []),
      ] as const,
    filePreview: (workspace: string, containerId: string, path: string, maxBytes: number) =>
      [
        ...workspaceRoot(workspace),
        "container-file-previews",
        containerId,
        path,
        maxBytes,
      ] as const,
  },
  sandboxes: {
    list: (workspace: string, app: string, limit: number) =>
      [...workspaceRoot(workspace), "containers", "list", "sandboxes", { app, limit }] as const,
    stats: (workspace: string, app: string) =>
      [...workspaceRoot(workspace), "containers", "list", "sandbox-stats", { app }] as const,
    processes: (workspace: string, containerId: string) =>
      [...workspaceRoot(workspace), "sandboxes", "processes", containerId] as const,
    ports: (workspace: string, containerId: string) =>
      [...workspaceRoot(workspace), "sandboxes", "ports", containerId] as const,
  },
  compute: {
    summary: (workspaceId: string) =>
      [...workspaceRoot(workspaceId), "compute", "summary"] as const,
  },
  storage: {
    root: (workspace: string) => [...workspaceRoot(workspace), "storage"] as const,
    artifacts: (workspace: string) =>
      [...workspaceRoot(workspace), "storage", "artifacts"] as const,
    secrets: (workspace: string) => [...workspaceRoot(workspace), "storage", "secrets"] as const,
    volumes: (workspace: string) => [...workspaceRoot(workspace), "storage", "volumes"] as const,
    disks: (workspace: string) => [...workspaceRoot(workspace), "storage", "disks"] as const,
    allDisks: (workspace: string) =>
      [...workspaceRoot(workspace), "storage", "disks", "all"] as const,
    images: (workspace: string) => [...workspaceRoot(workspace), "storage", "images"] as const,
    volumePath: (workspace: string, volume: string, path?: string) =>
      [
        ...workspaceRoot(workspace),
        "storage",
        "volume-path",
        volume,
        ...(path ? [path] : []),
      ] as const,
  },
  databases: {
    root: (workspace: string) => [...workspaceRoot(workspace), "databases"] as const,
    options: (workspace: string) => [...workspaceRoot(workspace), "databases", "options"] as const,
    list: (workspace: string) => [...workspaceRoot(workspace), "databases", "list"] as const,
    detail: (workspace: string, databaseId: string) =>
      [...workspaceRoot(workspace), "databases", "detail", databaseId] as const,
    backups: (workspace: string, databaseId: string | null) =>
      [...workspaceRoot(workspace), "databases", "backups", databaseId] as const,
    credentials: (workspace: string, databaseId: string) =>
      [...workspaceRoot(workspace), "databases", "credentials", databaseId] as const,
  },
  collections: {
    list: (workspace: string, kind: CollectionKind) =>
      [...workspaceRoot(workspace), "collections", kind] as const,
    resource: (workspace: string, kind: "map" | "queue", name: string) =>
      [...workspaceRoot(workspace), "collections", kind, name] as const,
    queue: (workspace: string, name: string) =>
      [...workspaceRoot(workspace), "collections", "queue", name, "info"] as const,
    queueHead: (workspace: string, name: string) =>
      [...workspaceRoot(workspace), "collections", "queue", name, "head"] as const,
    map: (workspace: string, name: string) =>
      [...workspaceRoot(workspace), "collections", "map", name, "info"] as const,
    mapKeys: (workspace: string, name: string) =>
      [...workspaceRoot(workspace), "collections", "map", name, "keys"] as const,
    mapValue: (workspace: string, name: string, key: string | null) =>
      [...workspaceRoot(workspace), "collections", "map", name, "value", key] as const,
  },
  webhooks: {
    list: (workspace: string) => [...workspaceRoot(workspace), "webhooks", "list"] as const,
    deliveries: (workspace: string, webhookId: string) =>
      [...workspaceRoot(workspace), "webhooks", "deliveries", webhookId] as const,
  },
  logs: {
    history: (workspaceId: string, source: LogSource) =>
      [...workspaceRoot(workspaceId), "logs", "history", source] as const,
  },
} as const;

export type AccountScope = {
  search: string;
  role: Schemas["PlatformRole"] | null;
  status: Schemas["UserStatus"] | null;
};

export type FeedbackScope = {
  kind: Schemas["FeedbackKind"] | null;
  search: string;
};

export const EVERY_ACCOUNT: AccountScope = { search: "", role: null, status: null };

const accountRoot = ["account"] as const;

export const accountQueryKeys = {
  root: () => accountRoot,
  compute: {
    root: () => [...accountRoot, "compute"] as const,
    awsConnection: () => [...accountRoot, "compute", "aws-connection"] as const,
    instances: () => [...accountRoot, "compute", "instances"] as const,
    machines: () => [...accountRoot, "compute", "machines"] as const,
  },
  billing: () => [...accountRoot, "billing"] as const,
  metrics: {
    root: () => [...accountRoot, "metrics"] as const,
    summary: () => [...accountRoot, "metrics", "summary"] as const,
    activity: (scope: AccountActivityKeyParts) =>
      [...accountRoot, "metrics", "activity", scope] as const,
  },
  usage: {
    root: () => [...accountRoot, "usage"] as const,
    costs: (scope: AccountCostKeyParts) => [...accountRoot, "usage", "costs", scope] as const,
    series: (scope: AccountCostSeriesKeyParts) =>
      [...accountRoot, "usage", "cost-series", scope] as const,
    workload: (workloadId: string, range: MetricRange) =>
      [...accountRoot, "usage", "workload", workloadId, range] as const,
  },
  domains: () => [...accountRoot, "custom-domains"] as const,
  tokens: () => [...accountRoot, "tokens"] as const,
  invitation: (token: string) => [...accountRoot, "invitation", token] as const,
  admin: {
    root: () => [...accountRoot, "admin"] as const,
    fleet: {
      root: () => [...accountRoot, "admin", "fleet"] as const,
      summary: () => [...accountRoot, "admin", "fleet", "summary"] as const,
      nodes: () => [...accountRoot, "admin", "fleet", "nodes"] as const,
    },
    spend: () => [...accountRoot, "admin", "spend"] as const,
    alerts: () => [...accountRoot, "admin", "alerts"] as const,
    guard: () => [...accountRoot, "admin", "guard"] as const,
    metrics: (range: Schemas["AdminMetricsRange"]) =>
      [...accountRoot, "admin", "metrics", range] as const,
    feedback: Object.assign(
      (scope: FeedbackScope) => [...accountRoot, "admin", "feedback", scope] as const,
      { root: () => [...accountRoot, "admin", "feedback"] as const },
    ),
    accounts: Object.assign(
      (scope: AccountScope = EVERY_ACCOUNT) =>
        [...accountRoot, "admin", "accounts", scope] as const,
      { root: () => [...accountRoot, "admin", "accounts"] as const },
    ),
  },
} as const;

type WorkspaceLiveQueryMeta = {
  workspaceLiveEnabled: boolean;
  workspaceLiveCritical: boolean;
  workspaceLiveRecoverErrors: boolean;
};

export function workspaceLiveQueryMeta(
  critical: boolean,
  enabled = true,
  recoverErrors = true,
): WorkspaceLiveQueryMeta {
  return {
    workspaceLiveEnabled: enabled,
    workspaceLiveCritical: critical,
    workspaceLiveRecoverErrors: recoverErrors,
  };
}

export const criticalLiveQueryMeta = workspaceLiveQueryMeta(true);
