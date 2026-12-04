import type { Edge, Node } from "@xyflow/react";

import type { Schemas } from "@/lib/api/client";

export type MapDepth = 1 | 2 | 3;

export type WorkspaceContents = {
  workspace: Schemas["Workspace"];
  workloads: Schemas["Workload"][];
  containers: Schemas["Container"][];
};

export type WorkspaceNode = Node<{ name: string; apps: number; running: number }, "workspace">;

export type AppNode = Node<
  { workspace: string; name: string; paused: boolean; workloads: number; running: number },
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

export type MapNode = WorkspaceNode | AppNode | WorkloadNode | ContainerNode | GroupNode | IdleNode;

export type Size = { width: number; height: number };

type Tree = {
  id: string;
  size: Size;
  type: NonNullable<MapNode["type"]>;
  data: MapNode["data"];
  children: Tree[];
};

const SIZES = {
  workspace: { width: 248, height: 56 },
  app: { width: 248, height: 56 },
  workload: { width: 264, height: 56 },
  container: { width: 224, height: 44 },
  containers: { width: 224, height: 32 },
  idle: { width: 264, height: 32 },
} satisfies Record<string, Size>;

const SEPARATE_CONTAINERS = 4;

const LEVEL_GAP = 72;
const SIBLING_GAP = 40;
const FEWER_COLUMNS_MIN_GAIN = 1.15;
const APP_GAP = 40;
const STACK_GAP = 8;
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
  return { nodes, edges };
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
  const containers = groupBy(contents.containers, (container) =>
    workloadKey(container.app, container.function),
  );

  const apps = [...byApp.entries()]
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([name, appWorkloads]): Tree => {
      const appId = `${id}/app:${name}`;
      return {
        id: appId,
        size: SIZES.app,
        type: "app",
        data: {
          workspace: workspace.name,
          name,
          paused: appWorkloads.some((workload) => workload.app_state === "paused"),
          workloads: appWorkloads.length,
          running: running(appWorkloads),
        },
        children:
          depth === 1
            ? []
            : appChildren(appId, workspace.name, name, appWorkloads, containers, depth === 3),
      };
    });

  return {
    id,
    size: SIZES.workspace,
    type: "workspace",
    data: {
      name: workspace.name,
      apps: apps.length,
      running: running(workloads),
    },
    children: apps,
  };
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
    const own = (containers.get(workloadKey(workload.app, workload.name)) ?? []).filter(
      (container) => container.kind === undefined || container.kind === workload.kind,
    );
    if (own.length === 0 && workload.running_containers === 0) continue;
    const id = `${appId}/workload:${workload.id}`;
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
      id: `${appId}/idle`,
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

function workloadKey(app: string, name: string): string {
  return `${app}/${name}`;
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

function evenColumnsInNameOrder(tree: Tree, count: number): Columns {
  const apps = tree.children;
  const each = Math.ceil(apps.length / count);
  const columns: Tree[][] = [];
  for (let start = 0; start < apps.length; start += each) {
    columns.push(apps.slice(start, start + each));
  }
  const columnWidth = apps.reduce((widest, app) => Math.max(widest, blockWidth(app)), 0);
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
  let best = evenColumnsInNameOrder(tree, Math.max(1, tree.children.length));
  let bestFit = 0;
  for (let count = tree.children.length; count >= 1; count--) {
    const candidate = evenColumnsInNameOrder(tree, count);
    if (candidate.apps.length !== count) continue;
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
