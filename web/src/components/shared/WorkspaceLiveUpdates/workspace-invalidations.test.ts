import type { QueryKey } from "@tanstack/react-query";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { accountQueryKeys, workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { workspaceInvalidationTargets } from "./workspace-invalidations";

type Change = Omit<Partial<Schemas["ResourceChange"]>, "topic"> & { topic: string };

const keys = workspaceQueryKeys;
const usage = accountQueryKeys.usage.root();
const grouped = { resource_id: undefined, count: 40 };

const rows: { name: string; change: Change; refreshes: QueryKey[] }[] = [
  {
    name: "a disk",
    change: { topic: "storage.disks" },
    refreshes: [keys.storage.disks("dev")],
  },
  {
    name: "a task",
    change: {
      topic: "tasks",
      resource_id: "task-2",
      task_id: "task-2",
      root_task_id: "task-1",
      container_id: "container-1",
      deployment_id: "workload-1",
    },
    refreshes: [
      keys.tasks.lists("dev"),
      keys.tasks.detail("dev", "task-2"),
      keys.tasks.callGraph("dev", "task-1"),
      keys.containers.detail("dev", "container-1"),
      keys.containers.lifecycle("dev", "container-1"),
      keys.tasks.aggregates("dev"),
      keys.apps.summaries("dev"),
      keys.apps.activities("dev"),
      keys.workloads.activity("dev", "workload-1"),
    ],
  },
  {
    name: "many tasks at once",
    change: { topic: "tasks", ...grouped },
    refreshes: [
      keys.tasks.lists("dev"),
      keys.tasks.details("dev"),
      keys.tasks.callGraphs("dev"),
      keys.tasks.aggregates("dev"),
      keys.apps.summaries("dev"),
      keys.apps.activities("dev"),
      keys.workloads.activities("dev"),
    ],
  },
  {
    name: "requests recorded for one workload",
    change: { topic: "requests", ...grouped, deployment_id: "workload-1" },
    refreshes: [keys.requests.lists("dev"), keys.workloads.activity("dev", "workload-1")],
  },
  {
    name: "requests recorded across workloads",
    change: { topic: "requests", ...grouped },
    refreshes: [keys.requests.lists("dev"), keys.workloads.activities("dev")],
  },
  {
    name: "a container running a task",
    change: {
      topic: "containers",
      resource_id: "container-1",
      task_id: "task-1",
      deployment_id: "workload-1",
    },
    refreshes: [
      keys.containers.lists("dev"),
      keys.containers.detail("dev", "container-1"),
      keys.containers.lifecycle("dev", "container-1"),
      keys.tasks.detail("dev", "task-1"),
      keys.tasks.callGraphs("dev"),
      keys.workloads.lists("dev"),
      keys.workloads.details("dev"),
      keys.apps.details("dev"),
      keys.apps.summaries("dev"),
    ],
  },
  {
    name: "a cold start",
    change: {
      topic: "containers",
      change: "created",
      resource_id: "container-1",
      deployment_id: "workload-1",
    },
    refreshes: [
      keys.containers.lists("dev"),
      keys.containers.detail("dev", "container-1"),
      keys.containers.lifecycle("dev", "container-1"),
      keys.tasks.callGraphs("dev"),
      keys.workloads.lists("dev"),
      keys.workloads.details("dev"),
      keys.apps.details("dev"),
      keys.apps.summaries("dev"),
      keys.workloads.activity("dev", "workload-1"),
    ],
  },
  {
    name: "a volume",
    change: { topic: "storage.volumes" },
    refreshes: [keys.storage.volumes("dev")],
  },
  {
    name: "a deleted volume",
    change: { topic: "storage.volumes", change: "deleted" },
    refreshes: [keys.storage.volumes("dev"), usage],
  },
  {
    name: "a database",
    change: { topic: "databases", resource_id: "database-1" },
    refreshes: [keys.databases.root("dev")],
  },
  { name: "charges", change: { topic: "usage", ...grouped }, refreshes: [usage] },
  { name: "a topic newer than the page", change: { topic: "future" }, refreshes: [] },
];

it.each(rows)("refreshes the views that show $name", ({ change, refreshes }) => {
  const targets = workspaceInvalidationTargets("dev", {
    change: "updated",
    resource_id: "resource-1",
    ...change,
  } as Schemas["ResourceChange"]);

  expect(viewSet(targets.map((target) => target.queryKey))).toEqual(viewSet(refreshes));
});

function viewSet(queryKeys: readonly QueryKey[]): Set<string> {
  return new Set(queryKeys.map((queryKey) => JSON.stringify(queryKey)));
}
