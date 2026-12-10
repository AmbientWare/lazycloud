import { describe, expect, it } from "vitest";

import { workload, workspace } from "@/test/fixtures";

import {
  buildMapGraph,
  LINK_EDGE,
  type LinkData,
  type Resource,
  type WorkspaceContents,
} from "./graph";

const canvas = { width: 1400, height: 900 };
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

function contents(resources: Resource[]): WorkspaceContents {
  return {
    workspace: ws,
    workloads: [render],
    containers: [
      {
        id: "c1",
        app: "studio",
        function: "render",
        kind: "function",
        state: "ready",
      } as WorkspaceContents["containers"][number],
    ],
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
  it("lists the resources in use first and folds the rest into one row", () => {
    const graph = buildMapGraph(contents(secrets(12, (index) => index >= 9)), 3, canvas);
    const shown = graph.nodes
      .filter((node) => node.type === "resource" || node.type === "more")
      .map((node) => (node.type === "more" ? `+${node.data.count}` : node.data.resource.name));

    expect(shown).toEqual(["SECRET_09", "SECRET_10", "SECRET_11", "SECRET_00", "SECRET_01", "+7"]);
  });

  it("links a workload to the row that holds each resource it uses", () => {
    const graph = buildMapGraph(
      contents(secrets(12, (index) => index === 0 || index >= 10)),
      3,
      canvas,
    );

    expect(links(graph)).toEqual([
      { source: "workload:w1", target: "secret:SECRET_00", resources: ["secret:SECRET_00"] },
      { source: "workload:w1", target: "secret:SECRET_10", resources: ["secret:SECRET_10"] },
      { source: "workload:w1", target: "secret:SECRET_11", resources: ["secret:SECRET_11"] },
    ]);
  });

  it("links to the kind when its resources are folded away", () => {
    const graph = buildMapGraph(contents(secrets(3, () => true)), 2, canvas);

    expect(links(graph)).toEqual([
      {
        source: "workload:w1",
        target: "kind:secret",
        resources: ["secret:SECRET_00", "secret:SECRET_01", "secret:SECRET_02"],
      },
    ]);
  });

  it("shows no data column for a workspace without resources", () => {
    const graph = buildMapGraph(contents([]), 3, canvas);

    expect(graph.nodes.some((node) => node.type === "data")).toBe(false);
  });
});
