import { describe, expect, it } from "vitest";

import { container, workload, workspace } from "@/test/fixtures";

import { buildMapGraph, type Resource, type WorkspaceContents } from "./graph";
import { LINK_EDGE } from "./layout";
import { openAtFirst } from "./view";

const app = "workspace:ws-1/app:studio";
const data = "workspace:ws-1/data";
const ws = workspace("ws-1", "acme");
const render = workload({ id: "w1", app: "studio", name: "render" });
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

function contents(resources: Resource[]): WorkspaceContents {
  return {
    workspace: ws,
    workloads: [render],
    containers: [container({ id: "c1", app: "studio", name: "render", kind: "function" })],
    resources,
  };
}

function links(graph: ReturnType<typeof buildMapGraph>) {
  return graph.edges
    .filter((edge) => edge.type === LINK_EDGE)
    .map((edge) => ({
      source: edge.source.split("/").at(-1),
      target: edge.target.split("/").at(-1),
    }));
}

describe("workspace map data", () => {
  it.each<{
    name: string;
    resources: Resource[];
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
        { source: "workload:w1", target: "secret:SECRET_00" },
        { source: "workload:w1", target: "secret:SECRET_10" },
        { source: "workload:w1", target: "more" },
      ],
    },
    {
      name: "the closed cards that hold them, with cards left open inside",
      resources: secrets(2, () => true),
      open: [[`${data}/kind:secret`, 8]],
      linked: [{ source: "app:studio", target: "data" }],
    },
  ])("links $name", ({ resources, open, linked }) => {
    const graph = buildMapGraph(contents(resources), new Map(open), new Set());

    expect(links(graph)).toEqual(linked);
  });

  it("shows what each active app is running from the start, however little room there is", () => {
    const apps = Array.from({ length: 40 }, (_, index) => `app-${index}`);
    const active = apps.slice(-4);
    const crowded: WorkspaceContents = {
      ...contents(secrets(40, () => false)),
      workloads: apps.flatMap((name) =>
        ["busy", "idle-1", "idle-2", "idle-3"].map((job) =>
          workload({ id: `${name}/${job}`, app: name, name: job }),
        ),
      ),
      containers: active.map((name) =>
        container({ id: name, app: name, name: "busy", kind: "function" }),
      ),
    };

    const open = openAtFirst(crowded, { width: 360, height: 640 });
    const shown = buildMapGraph(crowded, open, new Set()).nodes.map((node) => node.id);

    expect(shown).toEqual(
      expect.arrayContaining(
        active.map((name) => `workspace:ws-1/app:${name}/workload:${name}/busy`),
      ),
    );
  });

  it("keeps an app someone opened in view while others start", () => {
    const names = Array.from({ length: 20 }, (_, index) => `app-${index + 10}`);
    const busy: WorkspaceContents = {
      ...contents([]),
      workloads: names.map((name) => workload({ id: name, app: name, name: "job" })),
      containers: names
        .slice(-3)
        .map((name) => container({ id: name, app: name, name: "job", kind: "function" })),
    };
    const opened = "workspace:ws-1/app:app-21";

    const { nodes } = buildMapGraph(busy, new Map([[opened, 8]]), new Set());

    expect(nodes.map((node) => node.id)).toContain(`${opened}/workload:app-21`);
  });
});
