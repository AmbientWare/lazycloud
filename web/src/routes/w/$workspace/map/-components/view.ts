import type { Dimensions, Rect, Viewport, XYPosition } from "@xyflow/react";

import {
  dataNodeId,
  FIRST_ROWS,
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
const MAX_OFF_CENTER = 0.15;
const ACTIVE_ROWS = [FIRST_ROWS, 3];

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

type Openable = { id: string; active: number };

export function worthOpening(contents: WorkspaceContents): Openable[] {
  const apps = mapTree(contents, new Map())
    .children.filter((child) => child.type === "app")
    .map(({ id, data }) => ({ id, active: (data as AppNode["data"]).active }))
    .sort((left, right) => right.active - left.active);
  return contents.resources.length > 0
    ? [...apps, { id: dataNodeId(contents.workspace), active: 0 }]
    : apps;
}

export function openAtFirst(contents: WorkspaceContents, canvas: Dimensions): OpenCards {
  const worth = worthOpening(contents);
  const showingActive = (most: number) =>
    worth
      .filter(({ active }) => active > 0)
      .reduce<OpenCards>(
        (cards, { id, active }) => opened(cards, id, Math.min(active, most)),
        new Map(),
      );
  const legibly = ACTIVE_ROWS.find(
    (most) => fitMap(contents, showingActive(most), canvas).viewport.zoom >= LEGIBLE_ZOOM,
  );
  return openWhileReadable(
    contents,
    showingActive(legibly ?? 1),
    worth.map(({ id }) => id),
    canvas,
  );
}

export function openWithActive(
  contents: WorkspaceContents,
  open: OpenCards,
  canvas: Dimensions,
): OpenCards {
  const first = openAtFirst(contents, canvas);
  const grown = [...first].reduce((cards, [id, rows]) => opened(cards, id, rows), open);
  const next = readable(fitMap(contents, grown, canvas)) ? grown : first;
  const same = next.size === open.size && [...next].every(([id, rows]) => open.get(id) === rows);
  return same ? open : next;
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
    if (readable(fitMap(contents, next, canvas))) cards = next;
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

function project(box: Rect, { x, y, zoom }: Viewport): Rect {
  return {
    x: x + box.x * zoom,
    y: y + box.y * zoom,
    width: box.width * zoom,
    height: box.height * zoom,
  };
}

export function panTo(box: Rect, viewport: Viewport, canvas: Dimensions): Viewport {
  const at = project(box, viewport);
  return {
    x: viewport.x + shift(at.x, at.width, canvas.width),
    y: viewport.y + shift(at.y, at.height, canvas.height),
    zoom: viewport.zoom,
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

export function centered(box: Rect, viewport: Viewport, canvas: Dimensions): boolean {
  const at = project(box, viewport);
  const right = at.x + (at.width - canvas.width) / 2;
  const down = at.y + (at.height - canvas.height) / 2;
  return (
    Math.abs(right) <= canvas.width * MAX_OFF_CENTER &&
    Math.abs(down) <= canvas.height * MAX_OFF_CENTER
  );
}

export function onScreen(box: Rect, viewport: Viewport, canvas: Dimensions): boolean {
  const at = project(box, viewport);
  return (
    at.x >= 0 && at.y >= 0 && at.x + at.width <= canvas.width && at.y + at.height <= canvas.height
  );
}
