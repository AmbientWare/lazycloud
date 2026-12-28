import { describe, expect, it } from "vitest";

import { container, workload, workspace } from "@/test/fixtures";

import { buildMapGraph, type LinkData, type Resource, type WorkspaceContents } from "./graph";
import { LINK_EDGE } from "./layout";

const app = "workspace:ws-1/app:studio";
const data = "workspace:ws-1/data";
const ws = workspace("ws-1", "acme");
const render = workload({ id: "w1", app: "studio", name: "render", running_containers: 1 });
const renderRef = { app: "studio", kind: "function" as const, name: "render" };

function secrets(count: number, usedBy: (index: number) => boolean): Resource[] {
  return Array.from({ length: count }, (_, index) => ({
    kind: "secret",
    name: `SECRET_${String(index).padStart(2, "0")}`,
    secret: {
      name: `SECRET_${String(index).padStart(2, "0")}`,
      created_at: "2026-11-01T00:00:00Z",
      updated_at: "2026-11-01T00:00:00Z",
      used_by: usedBy(index) ? [renderRef] : [],
    },
  }));
}

function contents(resources: Resource[], running: boolean): WorkspaceContents {
  return {
    workspace: ws,
    workloads: [{ ...render, running_containers: running ? 1 : 0 }],
    failedTasks: new Map(),
    containers: running
      ? [container({ id: "c1", app: "studio", name: "render", kind: "function" })]
      : [],
    resources,
  };
}

function links(graph: ReturnType<typeof buildMapGraph>) {
  return graph.edges
    .filter((edge) => edge.type === LINK_EDGE)
    .map((edge) => ({
      source: edge.source.split("/").at(-1),
      target: edge.target.split("/").at(-1),
      resources: (edge.data as LinkData).resources,
    }));
}

describe("workspace map data", () => {
  it.each<{
    name: string;
    resources: Resource[];
    running?: boolean;
    open: [string, number][];
    linked: object[];
  }>([
    {
      name: "a workload to each resource it uses, and to the row that folds the rest away",
      resources: secrets(12, (index) => index === 0 || index >= 10),
      open: [
        [app, 8],
        [data, 8],
        [`${data}/kind:secret`, 2],
      ],
      linked: [
        { source: "workload:w1", target: "secret:SECRET_00", resources: ["secret:SECRET_00"] },
        { source: "workload:w1", target: "secret:SECRET_10", resources: ["secret:SECRET_10"] },
        { source: "workload:w1", target: "more", resources: ["secret:SECRET_11"] },
      ],
    },
    {
      name: "the closed cards that hold them, with cards left open inside",
      resources: secrets(2, () => true),
      open: [[`${data}/kind:secret`, 8]],
      linked: [
        {
          source: "app:studio",
          target: "data",
          resources: ["secret:SECRET_00", "secret:SECRET_01"],
        },
      ],
    },
    {
      name: "the idle row that holds an idle workload to the kind that holds the resource",
      resources: secrets(1, () => true),
      running: false,
      open: [
        [app, 8],
        [data, 8],
      ],
      linked: [{ source: "idle", target: "kind:secret", resources: ["secret:SECRET_00"] }],
    },
  ])("links $name", ({ resources, running = true, open, linked }) => {
    const graph = buildMapGraph(contents(resources, running), new Map(open), new Set());

    expect(links(graph)).toEqual(linked);
  });
});
