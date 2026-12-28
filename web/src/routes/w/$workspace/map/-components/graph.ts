import type { Edge, Node } from "@xyflow/react";

import type { Schemas } from "@/lib/api/client";

import {
  LINK_EDGE,
  LINK_HANDLE,
  place,
  SIZES,
  type ColumnStarts,
  type Layout,
  type Tree,
} from "./layout";

export type WorkspaceContents = {
  workspace: Schemas["Workspace"];
  workloads: Schemas["Workload"][];
  containers: Schemas["Container"][];
  resources: Resource[];
  failedTasks: ReadonlyMap<string, number>;
};

export type Resource =
  | { kind: "database"; name: string; database: Schemas["Database"] }
  | { kind: "volume"; name: string; volume: Schemas["Volume"] }
  | { kind: "disk"; name: string; disk: Schemas["Disk"] }
  | { kind: "secret"; name: string; secret: Schemas["Secret"] }
  | { kind: "map"; name: string; map: Schemas["MapInfo"] }
  | { kind: "queue"; name: string; queue: Schemas["QueueInfo"] };

export type ResourceKind = Resource["kind"];

const RESOURCE_ORDER: ResourceKind[] = ["database", "volume", "disk", "secret", "map", "queue"];

const FIRST_ROWS = 8;
const MORE_ROWS = 25;

export type OpenCards = ReadonlyMap<string, number>;

export function opened(open: OpenCards, id: string): OpenCards {
  return new Map(open).set(id, FIRST_ROWS);
}

export function closed(open: OpenCards, id: string): OpenCards {
  const next = new Map(open);
  next.delete(id);
  return next;
}

export function extended(open: OpenCards, id: string): OpenCards {
  return new Map(open).set(id, (open.get(id) ?? 0) + MORE_ROWS);
}

export type Counts = { running: number; starting: number; failed: number };

export function liveCount({ running, starting }: Counts): number {
  return running + starting;
}

export type WorkspaceNode = Node<{ name: string; apps: number; counts: Counts }, "workspace">;

export type AppNode = Node<
  { workspace: string; name: string; paused: boolean; counts: Counts; open: boolean },
  "app"
>;

export type WorkloadNode = Node<
  { workspace: string; workload: Schemas["Workload"]; counts: Counts; open?: boolean },
  "workload"
>;

export type ContainerNode = Node<
  { workspace: string; workload: Schemas["Workload"]; container: Schemas["Container"] },
  "container"
>;

export type IdleNode = Node<{ count: number; open: boolean }, "idle">;

export type DataNode = Node<
  { resources: number; counts: Counts; linked?: number; open: boolean },
  "data"
>;

export type KindNode = Node<
  {
    workspace: string;
    kind: ResourceKind;
    count: number;
    counts: Counts;
    linked?: number;
    open: boolean;
  },
  "kind"
>;

export type ResourceNode = Node<{ workspace: string; resource: Resource }, "resource">;

export type MoreNode = Node<{ owner: string; label: string; linked?: number }, "more">;

export type MapNode =
  | WorkspaceNode
  | AppNode
  | WorkloadNode
  | ContainerNode
  | IdleNode
  | DataNode
  | KindNode
  | ResourceNode
  | MoreNode;

export type LinkData = { resources: string[] };

export type MapGraph = Layout & { edges: Edge[] };

export function buildMapGraph(
  contents: WorkspaceContents,
  open: OpenCards,
  columns: ColumnStarts,
): MapGraph {
  const { tree, foldedInto } = workspaceTree(contents, open);
  const layout = place(tree, columns);
  return { ...layout, edges: [...layout.edges, ...links(contents, layout.nodes, foldedInto)] };
}

export function mapTree(contents: WorkspaceContents, open: OpenCards): Tree {
  return workspaceTree(contents, open).tree;
}

function workspaceNodeId(workspace: Schemas["Workspace"]): string {
  return `workspace:${workspace.id}`;
}

function appNodeId(workspace: Schemas["Workspace"], app: string): string {
  return `${workspaceNodeId(workspace)}/app:${app}`;
}

function workloadNodeId(appId: string, workload: Schemas["Workload"]): string {
  return `${appId}/workload:${workload.id}`;
}

export function dataNodeId(workspace: Schemas["Workspace"]): string {
  return `${workspaceNodeId(workspace)}/data`;
}

function kindNodeId(workspace: Schemas["Workspace"], kind: ResourceKind): string {
  return `${dataNodeId(workspace)}/kind:${kind}`;
}

function resourceNodeId(workspace: Schemas["Workspace"], resource: Resource): string {
  return `${kindNodeId(workspace, resource.kind)}/${resource.kind}:${resource.name}`;
}

function usersOf(resource: Resource): Schemas["WorkloadRef"][] {
  switch (resource.kind) {
    case "volume":
      return resource.volume.used_by;
    case "secret":
      return resource.secret.used_by;
    case "disk":
      return resource.disk.holder ? [resource.disk.holder] : [];
    default:
      return [];
  }
}

export function resourceUnused(resource: Resource): boolean {
  return (
    (resource.kind === "volume" || resource.kind === "secret" || resource.kind === "disk") &&
    usersOf(resource).length === 0
  );
}

function links(
  contents: WorkspaceContents,
  nodes: MapNode[],
  foldedInto: ReadonlyMap<string, string>,
): Edge[] {
  const { workspace } = contents;
  const shown = new Set(nodes.map((node) => node.id));
  const visible = (id: string): string | undefined => {
    let at: string | undefined = id;
    while (at !== undefined && !shown.has(at)) at = foldedInto.get(at);
    return at;
  };
  const byRef = new Map(contents.workloads.map((workload) => [workloadKey(workload), workload]));
  const edges = new Map<string, Edge<LinkData>>();
  for (const resource of contents.resources) {
    const target = visible(resourceNodeId(workspace, resource));
    if (!target) continue;
    for (const ref of usersOf(resource)) {
      const workload = byRef.get(workloadKey(ref));
      if (!workload) continue;
      const source = visible(workloadNodeId(appNodeId(workspace, workload.app), workload));
      if (!source) continue;
      const id = `${source}~${target}`;
      const key = `${resource.kind}:${resource.name}`;
      const existing = edges.get(id);
      if (existing?.data) {
        existing.data.resources.push(key);
        continue;
      }
      edges.set(id, {
        id,
        source,
        sourceHandle: LINK_HANDLE,
        target,
        targetHandle: LINK_HANDLE,
        type: LINK_EDGE,
        className: "map-link",
        data: { resources: [key] },
      });
    }
  }
  return [...edges.values()];
}

function groupBy<Item>(items: Item[], key: (item: Item) => string): Map<string, Item[]> {
  const groups = new Map<string, Item[]>();
  for (const item of items) {
    const group = groups.get(key(item));
    if (group) group.push(item);
    else groups.set(key(item), [item]);
  }
  return groups;
}

function workspaceTree(
  contents: WorkspaceContents,
  open: OpenCards,
): { tree: Tree; foldedInto: ReadonlyMap<string, string> } {
  const { workspace, workloads } = contents;
  const containers = groupBy(contents.containers, containerKey);
  const foldedInto = new Map<string, string>();

  const rows = (owner: string, plural: string, children: Tree[]): Tree[] => {
    for (const child of children) foldedInto.set(child.id, owner);
    const limit = open.get(owner);
    if (limit === undefined) return [];
    if (children.length <= limit + 1) return children;
    const more = `${owner}/more`;
    const folded = children.slice(limit);
    for (const child of folded) foldedInto.set(child.id, more);
    return [
      ...children.slice(0, limit),
      {
        id: more,
        size: children[0].size,
        type: "more",
        data: { owner, label: `${folded.length.toLocaleString()} more ${plural}` },
        children: [],
      },
    ];
  };

  const workloadTree = (appId: string, workload: Schemas["Workload"], size: Tree["size"]): Tree => {
    const id = workloadNodeId(appId, workload);
    const own = containersOf(workload, containers);
    return {
      id,
      size,
      type: "workload",
      data: {
        workspace: workspace.name,
        workload,
        counts: workloadCounts(workload, own),
        open: own.length > 0 ? open.has(id) : undefined,
      },
      children: rows(
        id,
        "containers",
        own.map((container) => ({
          id: `${id}/container:${container.id}`,
          size: SIZES.nested,
          type: "container",
          data: { workspace: workspace.name, workload, container },
          children: [],
        })),
      ),
    };
  };

  const appTree = (name: string, own: Schemas["Workload"][]): Tree => {
    const id = appNodeId(workspace, name);
    const idleId = `${id}/idle`;
    const byName = [...own].sort((left, right) => left.name.localeCompare(right.name));
    const live = byName.filter((workload) => isLive(workload, containers));
    const idle = byName.filter((workload) => !isLive(workload, containers));
    const idleRows = rows(
      idleId,
      "idle workloads",
      idle.map((workload) => workloadTree(id, workload, SIZES.nested)),
    );
    const liveRows = rows(
      id,
      "workloads",
      live.map((workload) => workloadTree(id, workload, SIZES.row)),
    );
    const isOpen = open.has(id);
    foldedInto.set(idleId, id);
    const counts = total(
      own.map((workload) => workloadCounts(workload, containersOf(workload, containers))),
    );
    return {
      id,
      size: SIZES.head,
      type: "app",
      data: {
        workspace: workspace.name,
        name,
        paused: own.some((workload) => workload.app_state === "paused"),
        counts: { ...counts, failed: contents.failedTasks.get(name) ?? 0 },
        open: isOpen,
      },
      children:
        isOpen && idle.length > 0
          ? [
              ...liveRows,
              {
                id: idleId,
                size: SIZES.row,
                type: "idle",
                data: { count: idle.length, open: open.has(idleId) },
                children: idleRows,
              },
            ]
          : liveRows,
    };
  };

  const kindTree = (kind: ResourceKind, resources: Resource[]): Tree => {
    const id = kindNodeId(workspace, kind);
    const ordered = [...resources].sort(
      (left, right) => rank(left) - rank(right) || left.name.localeCompare(right.name),
    );
    return {
      id,
      size: SIZES.row,
      type: "kind",
      data: {
        workspace: workspace.name,
        kind,
        count: resources.length,
        counts: total(resources.map(resourceCounts)),
        open: open.has(id),
      },
      children: rows(
        id,
        `${kind}s`,
        ordered.map((resource) => ({
          id: resourceNodeId(workspace, resource),
          size: SIZES.nested,
          type: "resource",
          data: { workspace: workspace.name, resource },
          children: [],
        })),
      ),
    };
  };

  const apps = [...groupBy(workloads, (workload) => workload.app)]
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([name, own]) => appTree(name, own));
  const children = [...apps];
  if (contents.resources.length > 0) {
    const id = dataNodeId(workspace);
    const byKind = groupBy(contents.resources, (resource) => resource.kind);
    children.push({
      id,
      size: SIZES.head,
      type: "data",
      data: {
        resources: contents.resources.length,
        counts: total(contents.resources.map(resourceCounts)),
        open: open.has(id),
      },
      children: rows(
        id,
        "kinds",
        RESOURCE_ORDER.flatMap((kind) => {
          const resources = byKind.get(kind);
          return resources ? [kindTree(kind, resources)] : [];
        }),
      ),
    });
  }

  return {
    foldedInto,
    tree: {
      id: workspaceNodeId(workspace),
      size: SIZES.head,
      type: "workspace",
      data: {
        name: workspace.name,
        apps: apps.length,
        counts: total(apps.map((app) => (app.data as AppNode["data"]).counts)),
      },
      children,
    },
  };
}

function total(counts: Counts[]): Counts {
  return counts.reduce(
    (sum, item) => ({
      running: sum.running + item.running,
      starting: sum.starting + item.starting,
      failed: sum.failed + item.failed,
    }),
    { running: 0, starting: 0, failed: 0 },
  );
}

function containerKey({ app, name }: { app: string; name: string }): string {
  return `${app}/${name}`;
}

function containersOf(
  workload: Schemas["Workload"],
  containers: ReadonlyMap<string, Schemas["Container"][]>,
): Schemas["Container"][] {
  return (containers.get(containerKey(workload)) ?? []).filter(
    (container) => container.kind === undefined || container.kind === workload.kind,
  );
}

function isLive(
  workload: Schemas["Workload"],
  containers: ReadonlyMap<string, Schemas["Container"][]>,
): boolean {
  return workload.running_containers > 0 || containersOf(workload, containers).length > 0;
}

function workloadCounts(workload: Schemas["Workload"], own: Schemas["Container"][]): Counts {
  return {
    running: workload.running_containers,
    starting: own.filter(({ state }) => state === "pending" || state === "starting").length,
    failed: 0,
  };
}

export function resourceFailed(resource: Resource): boolean {
  if (resource.kind === "database") return resource.database.status.phase === "failed";
  return resource.kind === "disk" && resource.disk.failure !== undefined;
}

function resourceCounts(resource: Resource): Counts {
  const phase = resource.kind === "database" ? resource.database.status.phase : undefined;
  return {
    running: 0,
    starting: phase === "creating" || phase === "starting" ? 1 : 0,
    failed: resourceFailed(resource) ? 1 : 0,
  };
}

function rank(resource: Resource): number {
  if (resourceFailed(resource)) return Number.MIN_SAFE_INTEGER;
  return resourceUnused(resource) ? Number.MAX_SAFE_INTEGER : -usersOf(resource).length;
}

function workloadKey({ app, kind, name }: Schemas["WorkloadRef"]): string {
  return `${app}/${kind}/${name}`;
}
