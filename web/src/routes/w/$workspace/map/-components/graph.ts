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

const FIRST_APPS = 12;
export const FIRST_ROWS = 8;
const MORE_ROWS = 25;

export type OpenCards = ReadonlyMap<string, number>;

export function opened(open: OpenCards, id: string, rows = FIRST_ROWS): OpenCards {
  return new Map(open).set(id, Math.max(open.get(id) ?? 0, rows));
}

export function closed(open: OpenCards, id: string): OpenCards {
  const next = new Map(open);
  next.delete(id);
  return next;
}

export function extended(open: OpenCards, id: string): OpenCards {
  return new Map(open).set(id, (open.get(id) ?? FIRST_APPS) + MORE_ROWS);
}

function shownCount(length: number, limit: number): number {
  return length <= limit + 1 ? length : limit;
}

export type Counts = { running: number; starting: number };

export type WorkspaceNode = Node<{ name: string; counts: Counts }, "workspace">;

export type AppNode = Node<
  {
    workspace: string;
    name: string;
    paused: boolean;
    active: number;
    counts: Counts;
    open: boolean;
  },
  "app"
>;

export type WorkloadNode = Node<
  { workspace: string; workload: Schemas["Workload"]; containers: Schemas["Container"][] },
  "workload"
>;

export type DataNode = Node<{ failed: number; open: boolean }, "data">;

export type KindNode = Node<
  { workspace: string; kind: ResourceKind; failed: number; open: boolean },
  "kind"
>;

export type ResourceNode = Node<{ workspace: string; resource: Resource }, "resource">;

export type MoreNode = Node<{ owner: string; label: string }, "more">;

export type MapNode =
  WorkspaceNode | AppNode | WorkloadNode | DataNode | KindNode | ResourceNode | MoreNode;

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

export function workspaceNodeId(workspace: Schemas["Workspace"]): string {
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
  const edges = new Map<string, Edge>();
  for (const resource of contents.resources) {
    const target = visible(resourceNodeId(workspace, resource));
    if (!target) continue;
    for (const ref of usersOf(resource)) {
      const workload = byRef.get(workloadKey(ref));
      if (!workload) continue;
      const source = visible(workloadNodeId(appNodeId(workspace, workload.app), workload));
      if (!source) continue;
      const id = `${source}~${target}`;
      edges.set(id, {
        id,
        source,
        sourceHandle: LINK_HANDLE,
        target,
        targetHandle: LINK_HANDLE,
        type: LINK_EDGE,
        className: "map-link",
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

  const rows = (
    owner: string,
    plural: string,
    children: Tree[],
    limit = open.get(owner),
  ): Tree[] => {
    for (const child of children) foldedInto.set(child.id, owner);
    if (limit === undefined) return [];
    const shown = shownCount(children.length, limit);
    if (shown === children.length) return children;
    const more = `${owner}/more`;
    const folded = children.slice(shown);
    for (const child of folded) foldedInto.set(child.id, more);
    return [
      ...children.slice(0, shown),
      {
        id: more,
        size: children[0].size,
        type: "more",
        data: { owner, label: `${folded.length.toLocaleString()} more ${plural}` },
        children: [],
      },
    ];
  };

  const appTree = (name: string, own: Schemas["Workload"][]): Tree => {
    const id = appNodeId(workspace, name);
    const cards = own
      .map((workload) => ({ workload, containers: containersOf(workload, containers) }))
      .sort(
        (left, right) =>
          Number(right.containers.length > 0) - Number(left.containers.length > 0) ||
          left.workload.name.localeCompare(right.workload.name),
      );
    return {
      id,
      size: SIZES.head,
      type: "app",
      data: {
        workspace: workspace.name,
        name,
        paused: own.some((workload) => workload.app_state === "paused"),
        active: cards.filter((card) => card.containers.length > 0).length,
        counts: containerCounts(cards.flatMap((card) => card.containers)),
        open: open.has(id),
      },
      children: rows(
        id,
        "workloads",
        cards.map((card) => ({
          id: workloadNodeId(id, card.workload),
          size: SIZES.row,
          type: "workload",
          data: { workspace: workspace.name, ...card },
          children: [],
        })),
      ),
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
        failed: resources.filter(resourceFailed).length,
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

  const id = workspaceNodeId(workspace);
  const appLimit = open.get(id) ?? FIRST_APPS;
  const byApp = groupBy(workloads, (workload) => workload.app);
  const rankOf = (name: string): number => {
    if (byApp.get(name)?.some((own) => containersOf(own, containers).length > 0)) return 0;
    return open.has(appNodeId(workspace, name)) ? 1 : 2;
  };
  const ranked = [...byApp.keys()]
    .map((name) => ({ name, rank: rankOf(name) }))
    .sort((left, right) => left.rank - right.rank || left.name.localeCompare(right.name))
    .map(({ name }) => name);
  const shown = shownCount(ranked.length, appLimit);
  const apps = [
    ...ranked.slice(0, shown).sort((left, right) => left.localeCompare(right)),
    ...ranked.slice(shown),
  ].map((name) => appTree(name, byApp.get(name) ?? []));
  const children = [...rows(id, "apps", apps, appLimit)];
  if (contents.resources.length > 0) {
    const dataId = dataNodeId(workspace);
    const byKind = groupBy(contents.resources, (resource) => resource.kind);
    children.push({
      id: dataId,
      size: SIZES.head,
      type: "data",
      data: {
        failed: contents.resources.filter(resourceFailed).length,
        open: open.has(dataId),
      },
      children: rows(
        dataId,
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
      id,
      size: SIZES.head,
      type: "workspace",
      data: {
        name: workspace.name,
        counts: containerCounts(workloads.flatMap((own) => containersOf(own, containers))),
      },
      children,
    },
  };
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

export function containerCounts(containers: Schemas["Container"][]): Counts {
  const starting = containers.filter(
    ({ state }) => state === "pending" || state === "starting",
  ).length;
  return { running: containers.length - starting, starting };
}

export function resourceFailed(resource: Resource): boolean {
  if (resource.kind === "database") return resource.database.status.phase === "failed";
  return resource.kind === "disk" && resource.disk.failure !== undefined;
}

function rank(resource: Resource): number {
  if (resourceFailed(resource)) return Number.MIN_SAFE_INTEGER;
  return resourceUnused(resource) ? Number.MAX_SAFE_INTEGER : -usersOf(resource).length;
}

function workloadKey({ app, kind, name }: Schemas["WorkloadRef"]): string {
  return `${app}/${kind}/${name}`;
}
