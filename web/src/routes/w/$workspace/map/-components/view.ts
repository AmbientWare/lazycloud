import type { Dimensions, Rect, Viewport, XYPosition } from "@xyflow/react";

import {
  dataNodeId,
  liveCount,
  mapTree,
  opened,
  type AppNode,
  type OpenCards,
  type WorkspaceContents,
} from "./graph";
import { balancedStarts, boundsIn, type ColumnStarts } from "./layout";

export const MIN_ZOOM = 0.25;
export const MAX_ZOOM = 2;
const MAX_FIT_ZOOM = 1.1;
const READABLE_ZOOM = 0.85;
const LEGIBLE_ZOOM = 0.6;
const FIT_PADDING = 48;
const NARROW_FIT_PADDING = 16;
const NARROW_CANVAS = 640;
const PAN_MARGIN = 16;
const WORTH_MOVING_GAIN = 1.15;
const REBALANCE_GAIN = 1.05;

type Fit = { columns: ColumnStarts; viewport: Viewport };

export function fitMap(contents: WorkspaceContents, open: OpenCards, canvas: Dimensions): Fit {
  const tree = mapTree(contents, open);
  const fitIn = (count: number): Fit => {
    const columns = balancedStarts(tree, count);
    return { columns, viewport: fitViewport(boundsIn(tree, columns), canvas) };
  };
  let best = fitIn(Math.max(1, tree.children.length));
  for (let count = tree.children.length - 1; count >= 1; count--) {
    const next = fitIn(count);
    if (clearlyLarger(next.viewport, best.viewport)) best = next;
  }
  return best;
}

export function refit(
  contents: WorkspaceContents,
  open: OpenCards,
  canvas: Dimensions,
  columns: ColumnStarts,
): Fit {
  const best = fitMap(contents, open, canvas);
  const kept = fitViewport(boundsIn(mapTree(contents, open), columns), canvas);
  return best.viewport.zoom > kept.zoom * REBALANCE_GAIN ? best : { columns, viewport: kept };
}

export function clearlyLarger(next: Viewport, current: Viewport): boolean {
  return next.zoom > current.zoom * WORTH_MOVING_GAIN;
}

export function readable({ viewport }: Fit): boolean {
  return viewport.zoom >= READABLE_ZOOM;
}

export function worthOpening(contents: WorkspaceContents): string[] {
  const busiest = mapTree(contents, new Map())
    .children.filter((child) => child.type === "app")
    .map(({ id, data }) => ({ id, live: liveCount((data as AppNode["data"]).counts) }))
    .filter(({ live }) => live > 0)
    .sort((left, right) => right.live - left.live)
    .map(({ id }) => id);
  return contents.resources.length > 0 ? [...busiest, dataNodeId(contents.workspace)] : busiest;
}

export function openWhileReadable(
  contents: WorkspaceContents,
  open: OpenCards,
  ids: string[],
  canvas: Dimensions,
): OpenCards {
  let cards = open;
  for (const id of ids) {
    const next = opened(cards, id);
    if (!readable(fitMap(contents, next, canvas))) break;
    cards = next;
  }
  return cards;
}

function fitViewport(box: Rect, canvas: Dimensions): Viewport {
  const padding = canvas.width < NARROW_CANVAS ? NARROW_FIT_PADDING : FIT_PADDING;
  const zoom = Math.max(
    MIN_ZOOM,
    Math.min(
      MAX_FIT_ZOOM,
      (canvas.width - padding * 2) / box.width,
      (canvas.height - padding * 2) / box.height,
    ),
  );
  return {
    x: (canvas.width - box.width * zoom) / 2 - box.x * zoom,
    y: Math.max(padding, (canvas.height - box.height * zoom) / 2) - box.y * zoom,
    zoom,
  };
}

export function panTo(box: Rect, { x, y, zoom }: Viewport, canvas: Dimensions): Viewport {
  return {
    x: x + shift(x + box.x * zoom, box.width * zoom, canvas.width),
    y: y + shift(y + box.y * zoom, box.height * zoom, canvas.height),
    zoom,
  };
}

function shift(start: number, length: number, room: number): number {
  const before = start - PAN_MARGIN;
  if (before < 0) return -before;
  const past = start + length - (room - PAN_MARGIN);
  return past > 0 ? -Math.min(past, before) : 0;
}

export function legible({ x, y, zoom }: Viewport, point: XYPosition): Viewport {
  const next = Math.max(zoom, LEGIBLE_ZOOM);
  return { x: x + point.x * (zoom - next), y: y + point.y * (zoom - next), zoom: next };
}

export function onScreen(box: Rect, viewport: Viewport, canvas: Dimensions): boolean {
  const left = box.x * viewport.zoom + viewport.x;
  const top = box.y * viewport.zoom + viewport.y;
  return (
    left >= 0 &&
    top >= 0 &&
    left + box.width * viewport.zoom <= canvas.width &&
    top + box.height * viewport.zoom <= canvas.height
  );
}
