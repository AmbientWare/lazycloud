import type { Edge, Node } from "@xyflow/react";

import type { Schemas } from "@/lib/api/client";

export type MapDepth = 1 | 2 | 3;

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

const SHOWN_PER_KIND = 5;

export type WorkspaceNode = Node<{ name: string; apps: number; running: number }, "workspace">;

export type AppNode = Node<
  { workspace: string; name: string; paused: boolean; running: number },
  "app"
>;

export type WorkloadNode = Node<
  { workspace: string; workload: Schemas["Workload"]; containers: Schemas["Container"][] },
  "workload"
>;

export type ContainerNode = Node<
  { workspace: string; workload: Schemas["Workload"]; container: Schemas["Container"] },
  "container"
>;

export type GroupNode = Node<
  { workspace: string; workload: Schemas["Workload"]; containers: Schemas["Container"][] },
  "containers"
>;

export type IdleNode = Node<{ workspace: string; app: string; count: number }, "idle">;

export type DataNode = Node<{ resources: number; linked?: number }, "data">;

type KindData = { workspace: string; kind: ResourceKind; count: number; linked?: number };

export type KindNode = Node<KindData, "kind">;

export type ResourceNode = Node<{ workspace: string; resource: Resource }, "resource">;

export type MoreNode = Node<KindData, "more">;

export type MapNode =
  | WorkspaceNode
  | AppNode
  | WorkloadNode
  | ContainerNode
  | GroupNode
  | IdleNode
  | DataNode
  | KindNode
  | ResourceNode
  | MoreNode;

export type Size = { width: number; height: number };

type Tree = {
  id: string;
  size: Size;
  type: NonNullable<MapNode["type"]>;
  data: MapNode["data"];
  children: Tree[];
};

const SIZES = {
  workspace: { width: 232, height: 40 },
  app: { width: 232, height: 40 },
  workload: { width: 248, height: 36 },
  container: { width: 216, height: 32 },
  containers: { width: 216, height: 28 },
  idle: { width: 248, height: 28 },
  data: { width: 232, height: 40 },
  kind: { width: 248, height: 36 },
  resource: { width: 224, height: 32 },
  more: { width: 224, height: 28 },
} satisfies Record<NonNullable<MapNode["type"]>, Size>;

const SEPARATE_CONTAINERS = 4;

const LEVEL_GAP = 64;
const SIBLING_GAP = 40;
const FEWER_COLUMNS_MIN_GAIN = 1.15;
const APP_GAP = 32;
const STACK_GAP = 6;
const STACK_INDENT = 24;

export const STACK_HANDLE = "stack";
export const STACK_SPINE = STACK_INDENT / 2;

const APPS_ONLY_SCALE = 1.8;

export const DEPTH_ZOOM: Record<Exclude<MapDepth, 1>, number> = { 2: 0.7, 3: 1.15 };

export const MAX_FRAMED_ZOOM: Record<MapDepth, number> = {
  1: DEPTH_ZOOM[2] - 0.05,
  2: DEPTH_ZOOM[3] - 0.05,
  3: 1.5,
};

export const FRAME_PADDING = 48;

export const TRUNK_EDGE = "trunk";
export const LINK_EDGE = "link";
export const LINK_HANDLE = "link";

export function depthForZoom(zoom: number): MapDepth {
  if (zoom >= DEPTH_ZOOM[3]) return 3;
  return zoom >= DEPTH_ZOOM[2] ? 2 : 1;
}

export function workspaceNodeId(workspace: Schemas["Workspace"]): string {
  return `workspace:${workspace.id}`;
}

export function fitZoom(canvas: Size, width: number, height: number): number {
  return Math.min(
    (canvas.width - FRAME_PADDING * 2) / width,
    (canvas.height - FRAME_PADDING * 2) / height,
  );
}

export function buildMapGraph(
  contents: WorkspaceContents,
  depth: MapDepth,
  canvas: Size,
): { nodes: MapNode[]; edges: Edge[] } {
  const nodes: MapNode[] = [];
  const edges: Edge[] = [];
  const scale = depth === 1 ? APPS_ONLY_SCALE : 1;
  const tree = workspaceTree(contents, depth);
  placeWorkspace(tree, scale, bestColumns(tree, scale, depth, canvas), nodes, edges);
  edges.push(...links(contents, nodes));
  return { nodes, edges };
}

function appNodeId(workspace: Schemas["Workspace"], app: string): string {
  return `${workspaceNodeId(workspace)}/app:${app}`;
}

function workloadNodeId(appId: string, workload: Schemas["Workload"]): string {
  return `${appId}/workload:${workload.id}`;
}

function idleNodeId(appId: string): string {
  return `${appId}/idle`;
}

function dataNodeId(workspace: Schemas["Workspace"]): string {
  return `${workspaceNodeId(workspace)}/data`;
}

function kindNodeId(workspace: Schemas["Workspace"], kind: ResourceKind): string {
  return `${dataNodeId(workspace)}/kind:${kind}`;
}

function resourceNodeId(workspace: Schemas["Workspace"], resource: Resource): string {
  return `${kindNodeId(workspace, resource.kind)}/${resource.kind}:${resource.name}`;
}

function moreNodeId(workspace: Schemas["Workspace"], kind: ResourceKind): string {
  return `${kindNodeId(workspace, kind)}/more`;
}

export type LinkData = { resources: string[] };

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

function links(contents: WorkspaceContents, nodes: MapNode[]): Edge[] {
  const { workspace } = contents;
  const shown = new Set(nodes.map((node) => node.id));
  const byRef = new Map(contents.workloads.map((workload) => [workloadKey(workload), workload]));
  const edges = new Map<string, Edge<LinkData>>();
  for (const resource of contents.resources) {
    const target = [
      resourceNodeId(workspace, resource),
      moreNodeId(workspace, resource.kind),
      kindNodeId(workspace, resource.kind),
      dataNodeId(workspace),
    ].find((id) => shown.has(id));
    if (!target) continue;
    for (const ref of usersOf(resource)) {
      const workload = byRef.get(workloadKey(ref));
      if (!workload) continue;
      const appId = appNodeId(workspace, workload.app);
      const source = [workloadNodeId(appId, workload), idleNodeId(appId), appId].find((id) =>
        shown.has(id),
      );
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

function workspaceTree(contents: WorkspaceContents, depth: MapDepth): Tree {
  const { workspace, workloads } = contents;
  const id = workspaceNodeId(workspace);
  const byApp = groupBy(workloads, (workload) => workload.app);
  const containers = groupBy(
    contents.containers,
    (container) => `${container.app}/${container.function}`,
  );

  const apps = [...byApp.entries()]
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([name, appWorkloads]): Tree => {
      const appId = appNodeId(workspace, name);
      return {
        id: appId,
        size: SIZES.app,
        type: "app",
        data: {
          workspace: workspace.name,
          name,
          paused: appWorkloads.some((workload) => workload.app_state === "paused"),
          running: running(appWorkloads),
        },
        children:
          depth === 1
            ? []
            : appChildren(appId, workspace.name, name, appWorkloads, containers, depth === 3),
      };
    });

  const children = [...apps];
  if (contents.resources.length > 0) {
    children.push({
      id: dataNodeId(workspace),
      size: SIZES.data,
      type: "data",
      data: { resources: contents.resources.length },
      children: depth === 1 ? [] : kindTrees(contents, depth === 3),
    });
  }

  return {
    id,
    size: SIZES.workspace,
    type: "workspace",
    data: {
      name: workspace.name,
      apps: apps.length,
      running: running(workloads),
    },
    children,
  };
}

function kindTrees(contents: WorkspaceContents, expanded: boolean): Tree[] {
  const { workspace } = contents;
  const byKind = groupBy(contents.resources, (resource) => resource.kind);
  return RESOURCE_ORDER.flatMap((kind): Tree[] => {
    const resources = byKind.get(kind);
    if (!resources) return [];
    const kindId = kindNodeId(workspace, kind);
    const limit = resources.length <= SHOWN_PER_KIND + 1 ? resources.length : SHOWN_PER_KIND;
    const ordered = [...resources].sort(
      (left, right) => rank(left) - rank(right) || left.name.localeCompare(right.name),
    );
    const items: Tree[] = ordered.slice(0, limit).map((resource) => ({
      id: resourceNodeId(workspace, resource),
      size: SIZES.resource,
      type: "resource",
      data: { workspace: workspace.name, resource },
      children: [],
    }));
    if (ordered.length > limit) {
      items.push({
        id: moreNodeId(workspace, kind),
        size: SIZES.more,
        type: "more",
        data: { workspace: workspace.name, kind, count: ordered.length - limit },
        children: [],
      });
    }
    return [
      {
        id: kindId,
        size: SIZES.kind,
        type: "kind",
        data: { workspace: workspace.name, kind, count: resources.length },
        children: expanded ? items : [],
      },
    ];
  });
}

function rank(resource: Resource): number {
  if (resource.kind === "database") return resource.database.status.phase === "failed" ? -1 : 0;
  const users = usersOf(resource).length;
  return resourceUnused(resource) ? Number.MAX_SAFE_INTEGER : -users;
}

function appChildren(
  appId: string,
  workspace: string,
  app: string,
  workloads: Schemas["Workload"][],
  containers: Map<string, Schemas["Container"][]>,
  expanded: boolean,
): Tree[] {
  const live: Tree[] = [];
  for (const workload of [...workloads].sort((left, right) =>
    left.name.localeCompare(right.name),
  )) {
    const own = (containers.get(`${workload.app}/${workload.name}`) ?? []).filter(
      (container) => container.kind === undefined || container.kind === workload.kind,
    );
    if (own.length === 0 && workload.running_containers === 0) continue;
    const id = workloadNodeId(appId, workload);
    live.push({
      id,
      size: SIZES.workload,
      type: "workload",
      data: { workspace, workload, containers: own },
      children: expanded ? containerTrees(id, workspace, workload, own) : [],
    });
  }
  if (live.length < workloads.length) {
    live.push({
      id: idleNodeId(appId),
      size: SIZES.idle,
      type: "idle",
      data: { workspace, app, count: workloads.length - live.length },
      children: [],
    });
  }
  return live;
}

function containerTrees(
  workloadId: string,
  workspace: string,
  workload: Schemas["Workload"],
  containers: Schemas["Container"][],
): Tree[] {
  const trees = containers.slice(0, SEPARATE_CONTAINERS).map((container): Tree => ({
    id: `${workloadId}/container:${container.id}`,
    size: SIZES.container,
    type: "container",
    data: { workspace, workload, container },
    children: [],
  }));
  const rest = containers.slice(SEPARATE_CONTAINERS);
  if (rest.length > 0) {
    trees.push({
      id: `${workloadId}/containers`,
      size: SIZES.containers,
      type: "containers",
      data: { workspace, workload, containers: rest },
      children: [],
    });
  }
  return trees;
}

function workloadKey({ app, kind, name }: Schemas["WorkloadRef"]): string {
  return `${app}/${kind}/${name}`;
}

function running(workloads: Schemas["Workload"][]): number {
  return workloads.reduce((total, workload) => total + workload.running_containers, 0);
}

function blockWidth(tree: Tree): number {
  return tree.children.length > 0 ? STACK_INDENT + SIZES.workload.width : tree.size.width;
}

function blockHeight(tree: Tree): number {
  return tree.children.reduce(
    (total, child) => total + STACK_GAP + blockHeight(child),
    tree.size.height,
  );
}

type Columns = { apps: Tree[][]; columnWidth: number; width: number; height: number };

function appsOf(tree: Tree): Tree[] {
  return tree.children.filter((child) => child.type === "app");
}

function evenColumnsInNameOrder(tree: Tree, count: number): Columns {
  const apps = appsOf(tree);
  const each = Math.max(1, Math.ceil(apps.length / count));
  const columns: Tree[][] = [];
  for (let start = 0; start < apps.length; start += each) {
    columns.push(apps.slice(start, start + each));
  }
  const data = tree.children.find((child) => child.type === "data");
  if (data) columns.push([data]);
  const columnWidth = tree.children.reduce(
    (widest, child) => Math.max(widest, blockWidth(child)),
    0,
  );
  return {
    apps: columns,
    columnWidth,
    width: columns.length * columnWidth + Math.max(0, columns.length - 1) * SIBLING_GAP,
    height: columns.reduce(
      (tallest, column) =>
        Math.max(
          tallest,
          column.reduce((total, app) => total + APP_GAP + blockHeight(app), -APP_GAP),
        ),
      0,
    ),
  };
}

function bestColumns(tree: Tree, scale: number, depth: MapDepth, canvas: Size): Columns {
  const apps = appsOf(tree).length;
  const dataColumns = tree.children.length - apps;
  let best = evenColumnsInNameOrder(tree, Math.max(1, apps));
  let bestFit = 0;
  for (let count = Math.max(1, apps); count >= 1; count--) {
    const candidate = evenColumnsInNameOrder(tree, count);
    if (candidate.apps.length !== Math.min(count, apps) + dataColumns) continue;
    const width = Math.max(tree.size.width, candidate.width) * scale;
    const height = (tree.size.height + LEVEL_GAP + candidate.height) * scale;
    const fit = Math.min(MAX_FRAMED_ZOOM[depth], fitZoom(canvas, width, height));
    if (fit > bestFit * FEWER_COLUMNS_MIN_GAIN) {
      best = candidate;
      bestFit = fit;
    }
  }
  return best;
}

function placeWorkspace(
  tree: Tree,
  scale: number,
  layout: Columns,
  nodes: MapNode[],
  edges: Edge[],
): void {
  const block = Math.max(tree.size.width, layout.width);
  const at = (x: number) => x * scale;
  const gridLeft = (block - layout.width) / 2;
  const lastColumnLeft =
    gridLeft + Math.max(0, layout.apps.length - 1) * (layout.columnWidth + SIBLING_GAP);
  const center = (gridLeft + lastColumnLeft + SIZES.app.width) / 2;
  nodes.push(node(tree, at(center - tree.size.width / 2), 0, scale));

  const appsHangOffColumnSpine = layout.apps.some((column) => column.length > 1);
  const bus = tree.size.height + LEVEL_GAP / 2;
  layout.apps.forEach((column, index) => {
    const columnLeft = gridLeft + index * (layout.columnWidth + SIBLING_GAP);
    const spine = columnLeft - SIBLING_GAP / 2;
    let top = tree.size.height + LEVEL_GAP;
    for (const child of column) {
      const entry = columnLeft + child.size.width / 2;
      const middle = top + child.size.height / 2;
      const points: [number, number][] = appsHangOffColumnSpine
        ? [
            [center, tree.size.height],
            [center, bus],
            [spine, bus],
            [spine, middle],
            [columnLeft, middle],
          ]
        : [
            [center, tree.size.height],
            [center, bus],
            [entry, bus],
            [entry, top],
            [entry, top],
          ];
      edges.push({
        id: `${tree.id}>${child.id}`,
        source: tree.id,
        target: child.id,
        type: TRUNK_EDGE,
        data: { points: points.map(([x, y]) => [at(x), y * scale]) },
      });
      nodes.push(node(child, at(columnLeft), top * scale, scale));
      stack(
        child,
        at(columnLeft + STACK_INDENT),
        (top + child.size.height + STACK_GAP) * scale,
        scale,
        nodes,
        edges,
      );
      top += blockHeight(child) + APP_GAP;
    }
  });
}

function stack(
  parent: Tree,
  left: number,
  top: number,
  scale: number,
  nodes: MapNode[],
  edges: Edge[],
): number {
  let next = top;
  const spine = left - (STACK_INDENT - STACK_SPINE) * scale;
  for (const child of parent.children) {
    const middle = next + (child.size.height / 2) * scale;
    edges.push({
      id: `${parent.id}>${child.id}`,
      source: parent.id,
      sourceHandle: STACK_HANDLE,
      target: child.id,
      type: TRUNK_EDGE,
      data: {
        points: [
          [spine, top - STACK_GAP * scale],
          [spine, middle],
          [left, middle],
        ],
      },
    });
    nodes.push(node(child, left, next, scale));
    next += (child.size.height + STACK_GAP) * scale;
    next = stack(child, left + STACK_INDENT * scale, next, scale, nodes, edges);
  }
  return next;
}

function node(tree: Tree, x: number, y: number, scale: number): MapNode {
  const size = tree.size;
  return {
    id: tree.id,
    type: tree.type,
    data: tree.data,
    position: { x, y },
    width: size.width * scale,
    height: size.height * scale,
    style: { "--map-scale": scale },
  } as MapNode;
}
