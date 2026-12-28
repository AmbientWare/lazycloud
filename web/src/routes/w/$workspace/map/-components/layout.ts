import type { Dimensions, Edge, Rect } from "@xyflow/react";

import type { MapNode } from "./graph";

export type Tree = {
  id: string;
  size: Dimensions;
  type: NonNullable<MapNode["type"]>;
  data: MapNode["data"];
  children: Tree[];
};

export type Layout = {
  nodes: MapNode[];
  edges: Edge[];
  blocks: ReadonlyMap<string, Rect>;
  bounds: Rect;
};

export type ColumnStarts = ReadonlySet<string>;

const LEVEL_GAP = 56;
const COLUMN_GAP = 40;
const BLOCK_GAP = 24;
const STACK_GAP = 6;
const STACK_INDENT = 24;
const COLUMN_WIDTH = 296;

export const SIZES = {
  head: { width: COLUMN_WIDTH, height: 40 },
  row: { width: COLUMN_WIDTH - STACK_INDENT, height: 36 },
  nested: { width: COLUMN_WIDTH - STACK_INDENT * 2, height: 32 },
} satisfies Record<string, Dimensions>;

export const STACK_HANDLE = "stack";
export const STACK_SPINE = STACK_INDENT / 2;
export const LINK_HANDLE = "link";

export const TRUNK_EDGE = "trunk";
export const LINK_EDGE = "link";

export function boundsIn(tree: Tree, starts: ColumnStarts): Rect {
  const columns = inColumns(tree.children, starts);
  const tallest = Math.max(0, ...columns.map((column) => columnHeight(column.map(stackHeight))));
  const left = hangOffSpine(columns) ? -COLUMN_GAP / 2 : 0;
  return {
    x: left,
    y: 0,
    width: columnsWidth(columns) - left,
    height: tree.size.height + (columns.length > 0 ? LEVEL_GAP + tallest : 0),
  };
}

export function place(tree: Tree, starts: ColumnStarts): Layout {
  const columns = inColumns(tree.children, starts);
  const nodes: MapNode[] = [];
  const edges: Edge[] = [];
  const blocks = new Map<string, Rect>();
  const center = columnsWidth(columns) / 2;
  nodes.push(node(tree, center - tree.size.width / 2, 0));

  const bus = tree.size.height + LEVEL_GAP / 2;
  const onSpine = hangOffSpine(columns);
  columns.forEach((column, index) => {
    const left = index * (COLUMN_WIDTH + COLUMN_GAP);
    const spine = left - COLUMN_GAP / 2;
    let top = tree.size.height + LEVEL_GAP;
    for (const child of column) {
      const middle = top + child.size.height / 2;
      const entry = left + child.size.width / 2;
      edges.push(
        trunk(
          tree.id,
          child.id,
          onSpine
            ? [
                [center, tree.size.height],
                [center, bus],
                [spine, bus],
                [spine, middle],
                [left, middle],
              ]
            : [
                [center, tree.size.height],
                [center, bus],
                [entry, bus],
                [entry, top],
                [entry, top],
              ],
        ),
      );
      top = stack(child, left, top, nodes, edges, blocks) + BLOCK_GAP;
    }
  });
  return { nodes, edges, blocks, bounds: boundsIn(tree, starts) };
}

function hangOffSpine(columns: Tree[][]): boolean {
  return columns.some((column) => column.length > 1);
}

function columnsWidth(columns: Tree[][]): number {
  return Math.max(1, columns.length) * (COLUMN_WIDTH + COLUMN_GAP) - COLUMN_GAP;
}

function stackHeight(tree: Tree): number {
  return tree.children.reduce(
    (total, child) => total + STACK_GAP + stackHeight(child),
    tree.size.height,
  );
}

function inColumns(children: Tree[], starts: ColumnStarts): Tree[][] {
  const columns: Tree[][] = [];
  for (const child of children) {
    if (columns.length === 0 || starts.has(child.id)) columns.push([child]);
    else columns[columns.length - 1].push(child);
  }
  return columns;
}

export function balancedStarts(tree: Tree, count: number): ColumnStarts {
  if (count <= 1) return new Set();
  const data = tree.children.filter((child) => child.type === "data");
  const apps = tree.children
    .filter((child) => child.type !== "data")
    .map((child) => ({ id: child.id, height: stackHeight(child) }));
  const heights = apps.map(({ height }) => height);
  const room = Math.max(1, count - data.length);
  let low = Math.max(0, ...heights);
  let high = Math.max(low, columnHeight(heights));
  while (low < high) {
    const middle = Math.floor((low + high) / 2);
    if (startsWithin(apps, middle).length <= room) high = middle;
    else low = middle + 1;
  }
  return new Set([...startsWithin(apps, high), ...data.map(({ id }) => id)]);
}

function startsWithin(apps: { id: string; height: number }[], limit: number): string[] {
  const starts: string[] = [];
  let used = Infinity;
  for (const { id, height } of apps) {
    if (used + BLOCK_GAP + height > limit) {
      starts.push(id);
      used = height;
    } else {
      used += BLOCK_GAP + height;
    }
  }
  return starts;
}

function columnHeight(heights: number[]): number {
  return heights.reduce((total, height) => total + BLOCK_GAP + height, -BLOCK_GAP);
}

function stack(
  tree: Tree,
  left: number,
  top: number,
  nodes: MapNode[],
  edges: Edge[],
  blocks: Map<string, Rect>,
): number {
  nodes.push(node(tree, left, top));
  let bottom = top + tree.size.height;
  const spine = left + STACK_SPINE;
  const start = bottom;
  for (const child of tree.children) {
    const childTop = bottom + STACK_GAP;
    const middle = childTop + child.size.height / 2;
    edges.push({
      ...trunk(tree.id, child.id, [
        [spine, start],
        [spine, middle],
        [left + STACK_INDENT, middle],
      ]),
      sourceHandle: STACK_HANDLE,
    });
    bottom = stack(child, left + STACK_INDENT, childTop, nodes, edges, blocks);
  }
  blocks.set(tree.id, { x: left, y: top, width: COLUMN_WIDTH, height: bottom - top });
  return bottom;
}

function trunk(source: string, target: string, points: [number, number][]): Edge {
  return { id: `${source}>${target}`, source, target, type: TRUNK_EDGE, data: { points } };
}

function node(tree: Tree, x: number, y: number): MapNode {
  return {
    id: tree.id,
    type: tree.type,
    data: tree.data,
    position: { x, y },
    width: tree.size.width,
    height: tree.size.height,
  } as MapNode;
}
