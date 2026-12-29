import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type SyntheticEvent,
} from "react";
import {
  Background,
  BackgroundVariant,
  ControlButton,
  Controls,
  MiniMap,
  ReactFlow,
  type Dimensions,
  type Edge,
  type ReactFlowInstance,
  type Rect,
  type Viewport,
  type XYPosition,
} from "@xyflow/react";
import { ChevronsDownUp, Maximize } from "lucide-react";

import "@xyflow/react/dist/style.css";
import "../map.css";

import { prefersReducedMotion } from "@/hooks/use-media-query";
import { cn, isEditableTarget } from "@/lib/utils";

import { MapActionsContext, type MapActions } from "./actions";
import {
  buildMapGraph,
  closed,
  extended,
  mapTree,
  opened,
  workspaceNodeId,
  type MapGraph,
  type MapNode,
  type OpenCards,
  type WorkspaceContents,
} from "./graph";
import { LINK_EDGE } from "./layout";
import { mapEdgeTypes } from "./MapEdges";
import { mapNodeTypes } from "./MapNodes";
import {
  centered,
  clearlyLarger,
  fitMap,
  legible,
  MAX_ZOOM,
  MIN_ZOOM,
  onScreen,
  openAtFirst,
  openWhileReadable,
  openWithActive,
  panTo,
  readable,
  refit,
  worthOpening,
} from "./view";

const GLIDE_MS = 250;
const MOVED_PX = 4;
const POINTER_STILL_MS = 1500;
const OVERLAY_SELECTOR = '[role="dialog"], [role="menu"], [role="listbox"]';
const MINIMAP_SELECTOR = ".react-flow__minimap";
const NOTHING_OPEN: OpenCards = new Map();

type Placed = { contents: WorkspaceContents; graph: MapGraph; size: Dimensions };

type Opened = { ownerId: string; fromId: string };

export function WorkspaceMap({ contents }: { contents: WorkspaceContents }) {
  const panel = useRef<HTMLDivElement>(null);
  const [size, setSize] = useState<Dimensions | null>(null);
  useLayoutEffect(() => {
    const element = panel.current;
    if (!element) return;
    const measure = () => {
      const { width, height } = element.getBoundingClientRect();
      if (width === 0 || height === 0) return;
      setSize((current) =>
        current?.width === width && current.height === height ? current : { width, height },
      );
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  return (
    <div ref={panel} className="size-full">
      {size ? <MeasuredMap contents={contents} size={size} /> : null}
    </div>
  );
}

function MeasuredMap({ contents, size }: { contents: WorkspaceContents; size: Dimensions }) {
  const [flow, setFlow] = useState<ReactFlowInstance<MapNode, Edge> | null>(null);
  const canvas = useRef<HTMLDivElement>(null);
  const [opening] = useState(() => {
    const cards = openAtFirst(contents, size);
    return { open: cards, ...fitMap(contents, cards, size) };
  });
  const [open, setOpen] = useState(opening.open);
  const [columns, setColumns] = useState(opening.columns);
  const graph = useMemo(() => buildMapGraph(contents, open, columns), [contents, open, columns]);

  const placed = useRef<Placed>({ contents, graph, size });
  const justOpened = useRef<Opened | null>(null);
  const lastOpened = useRef<string | null>(null);
  const toOpen = useRef<string[]>([]);
  const arrangedByPerson = useRef(false);
  const closedByPerson = useRef<ReadonlySet<string>>(new Set());
  const hovered = useRef<string | null>(null);
  const [pointed, setPointed] = useState<string | null>(null);

  const ownView = useRef<Viewport | null>(opening.viewport);
  const personMoveStart = useRef<Viewport | null>(null);
  const holding = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => () => clearTimeout(holding.current), []);

  const move = useCallback(
    (viewport: Viewport, { glide }: { glide: boolean }) => {
      if (!flow) return;
      const duration = glide && !prefersReducedMotion() ? GLIDE_MS : 0;
      canvas.current?.toggleAttribute("data-glide", glide);
      if (ownView.current !== null) ownView.current = viewport;
      void flow.setViewport(viewport, { duration, interpolate: "linear" });
    },
    [flow],
  );

  const fit = useCallback(
    (cards: OpenCards) => {
      const target = fitMap(contents, cards, size);
      ownView.current = target.viewport;
      lastOpened.current = null;
      setOpen(cards);
      setColumns(target.columns);
      move(target.viewport, { glide: true });
    },
    [contents, size, move],
  );

  const reveal = useCallback(
    (box: Rect, options: { glide: boolean }) => {
      if (!flow) return;
      const view = ownView.current ?? flow.getViewport();
      move(panTo(box, legible(view, box), size), options);
    },
    [flow, size, move],
  );

  const follow = useCallback(() => {
    const own = ownView.current;
    if (own === null) return;
    const fresh = toOpen.current;
    toOpen.current = [];
    const cards = arrangedByPerson.current
      ? openWhileReadable(contents, open, fresh, size)
      : openWithActive(contents, open, size);
    const next = refit(contents, cards, size, columns);
    if (
      cards === open &&
      onScreen(graph.bounds, own, size) &&
      centered(graph.bounds, own, size) &&
      !clearlyLarger(next.viewport, own)
    ) {
      return;
    }
    if (lastOpened.current !== null && !readable(next)) return;
    setOpen(cards);
    setColumns(next.columns);
    move(next.viewport, { glide: true });
  }, [contents, open, columns, graph, size, move]);

  const leaveToPerson = () => {
    ownView.current = null;
  };
  const leaveIfOnMinimap = ({ target }: SyntheticEvent) => {
    if (target instanceof Element && target.closest(MINIMAP_SELECTOR)) leaveToPerson();
  };

  const latestFollow = useRef(follow);
  useLayoutEffect(() => {
    latestFollow.current = follow;
  }, [follow]);
  const pointerMovedAt = useRef(-Infinity);
  const followLater = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => () => clearTimeout(followLater.current), []);
  const followWhenPointerStill = useCallback(() => {
    clearTimeout(followLater.current);
    followLater.current = setTimeout(() => {
      followLater.current = undefined;
      latestFollow.current();
    }, POINTER_STILL_MS);
  }, []);

  const actions = useMemo((): MapActions => {
    const show = (ownerId: string, fromId: string, next: OpenCards) => {
      justOpened.current = { ownerId, fromId };
      lastOpened.current = ownerId;
      setOpen(next);
    };
    return {
      fit: () => {
        const fresh = toOpen.current;
        toOpen.current = [];
        fit(
          arrangedByPerson.current
            ? openWhileReadable(contents, open, fresh, size)
            : openAtFirst(contents, size),
        );
      },
      closeAll: () => {
        arrangedByPerson.current = true;
        closedByPerson.current = new Set(graph.blocks.keys());
        toOpen.current = [];
        fit(NOTHING_OPEN);
      },
      toggle: (id) => {
        arrangedByPerson.current = true;
        const byPerson = new Set(closedByPerson.current);
        if (!open.has(id)) {
          byPerson.delete(id);
          closedByPerson.current = byPerson;
          show(id, id, opened(open, id));
          return;
        }
        closedByPerson.current = byPerson.add(id);
        toOpen.current = toOpen.current.filter((waiting) => waiting !== id);
        canvas.current?.toggleAttribute("data-glide", true);
        if (lastOpened.current === id) lastOpened.current = null;
        setOpen(closed(open, id));
      },
      showMore: (ownerId, moreId) => {
        arrangedByPerson.current = true;
        const next = extended(open, ownerId);
        if (ownerId !== workspaceNodeId(contents.workspace)) {
          show(ownerId, moreId, next);
          return;
        }
        fit(next);
        const { children } = mapTree(contents, next);
        const added = children.find((child) => !graph.nodes.some((node) => node.id === child.id));
        if (added && !children.some((child) => child.id === moreId)) {
          focusCard(canvas.current, added.id);
        }
      },
    };
  }, [contents, size, fit, graph, open]);

  useLayoutEffect(() => {
    if (!flow) return;
    const before = placed.current;
    placed.current = { contents, graph, size };

    if (before.size !== size) {
      if (ownView.current === null) return;
      const cards = arrangedByPerson.current ? open : openAtFirst(contents, size);
      const whole = fitMap(contents, cards, size);
      const block = lastOpened.current ? graph.blocks.get(lastOpened.current) : undefined;
      if (block && !readable(whole)) {
        reveal(block, { glide: false });
        return;
      }
      setOpen(cards);
      setColumns(whole.columns);
      move(whole.viewport, { glide: false });
      return;
    }

    const shown = justOpened.current;
    if (shown) {
      justOpened.current = null;
      const block = graph.blocks.get(shown.ownerId);
      const from = positionOf(before.graph, shown.fromId);
      if (!block || !from) return;
      const box = { ...block, y: from.y, height: block.y + block.height - from.y };
      reveal(box, { glide: true });
      if (!positionOf(graph, shown.fromId)) focusRowAt(canvas.current, graph, from);
      return;
    }

    if (before.contents === contents) return;
    const wasActive = new Map(worthOpening(before.contents).map(({ id, active }) => [id, active]));
    toOpen.current = worthOpening(contents)
      .filter(({ id, active }) => {
        if (closedByPerson.current.has(id)) return false;
        const newlyWorthOpening = !wasActive.has(id) || (active > 0 && !wasActive.get(id));
        return newlyWorthOpening || toOpen.current.includes(id);
      })
      .map(({ id }) => id);
    canvas.current?.toggleAttribute("data-glide", true);
    const pointing = performance.now() - pointerMovedAt.current < POINTER_STILL_MS;
    const under = pointing ? hovered.current : null;
    const from = under ? positionOf(before.graph, under) : undefined;
    const to = under ? positionOf(graph, under) : undefined;
    const { width, height } = before.graph.bounds;
    const sameSize = graph.bounds.width === width && graph.bounds.height === height;
    const settled = lastOpened.current !== null && sameSize && toOpen.current.length === 0;
    if (from && to) {
      if (!settled && followLater.current === undefined) followWhenPointerStill();
      if (from.x === to.x && from.y === to.y) return;
      const { x, y, zoom } = ownView.current ?? flow.getViewport();
      const element = canvas.current;
      element?.toggleAttribute("data-hold", true);
      clearTimeout(holding.current);
      holding.current = setTimeout(() => element?.removeAttribute("data-hold"), GLIDE_MS);
      move(
        { x: x + (from.x - to.x) * zoom, y: y + (from.y - to.y) * zoom, zoom },
        { glide: false },
      );
      element?.toggleAttribute("data-glide", true);
      return;
    }
    if (!settled) follow();
  }, [flow, contents, graph, open, size, move, reveal, follow, followWhenPointerStill]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (
        (event.key !== "f" && event.key !== "Escape") ||
        event.metaKey ||
        event.ctrlKey ||
        event.altKey
      )
        return;
      if (event.defaultPrevented || isEditableTarget(event.target)) return;
      if (event.target instanceof Element && event.target.closest(OVERLAY_SELECTOR)) return;
      event.preventDefault();
      actions.fit();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [actions]);

  const lit = useMemo(() => withLinksLit(graph, pointed), [graph, pointed]);

  return (
    <MapActionsContext.Provider value={actions}>
      <div
        ref={canvas}
        className="size-full"
        onPointerMove={() => {
          pointerMovedAt.current = performance.now();
          if (followLater.current !== undefined) followWhenPointerStill();
        }}
        onPointerDownCapture={leaveIfOnMinimap}
        onWheelCapture={leaveIfOnMinimap}
        onPointerUpCapture={() => {
          const own = ownView.current;
          if (own && flow && !sameView(own, flow.getViewport())) move(own, { glide: true });
        }}
        onFocus={(event) => {
          const id = event.target.closest(".react-flow__node")?.getAttribute("data-id") ?? null;
          setPointed(id);
          const node = graph.nodes.find((candidate) => candidate.id === id);
          if (!node || !event.target.matches(":focus-visible")) return;
          const { width = 0, height = 0 } = node;
          reveal({ ...node.position, width, height }, { glide: true });
        }}
        onBlur={() => setPointed(null)}
      >
        <ReactFlow
          className="workspace-map"
          forceColorMode="dark"
          nodes={lit.nodes}
          edges={lit.edges}
          nodeTypes={mapNodeTypes}
          edgeTypes={mapEdgeTypes}
          defaultViewport={opening.viewport}
          onInit={setFlow}
          onNodeMouseEnter={(_, node) => {
            hovered.current = node.id;
            setPointed(node.id);
          }}
          onNodeMouseLeave={() => {
            hovered.current = null;
            setPointed(null);
          }}
          onMoveStart={(event, viewport) => {
            if (event === null) return;
            personMoveStart.current = viewport;
            canvas.current?.removeAttribute("data-hold");
          }}
          onMove={(event, viewport) => {
            const start = personMoveStart.current;
            if (event !== null && start && !sameView(start, viewport)) ownView.current = null;
          }}
          minZoom={MIN_ZOOM}
          maxZoom={MAX_ZOOM}
          nodesDraggable={false}
          nodesConnectable={false}
          nodesFocusable={false}
          edgesFocusable={false}
          elementsSelectable={false}
          zoomOnDoubleClick={false}
          proOptions={{ hideAttribution: true }}
          aria-label="Workspace map of apps, workloads and data"
        >
          <Background variant={BackgroundVariant.Dots} gap={24} />
          <Controls
            showInteractive={false}
            showFitView={false}
            onZoomIn={leaveToPerson}
            onZoomOut={leaveToPerson}
            aria-label="Map controls. Press F to fit."
          >
            <ControlButton onClick={actions.fit} title="Fit view (F)" aria-label="Fit view (F)">
              <Maximize className="fill-none!" aria-hidden="true" />
            </ControlButton>
            <ControlButton
              onClick={actions.closeAll}
              disabled={open.size === 0}
              title="Close all"
              aria-label="Close all"
            >
              <ChevronsDownUp className="fill-none!" aria-hidden="true" />
            </ControlButton>
          </Controls>
          <MiniMap pannable zoomable className="max-md:hidden" style={{ width: 112, height: 80 }} />
        </ReactFlow>
      </div>
    </MapActionsContext.Provider>
  );
}

function positionOf(graph: MapGraph, id: string): XYPosition | undefined {
  return graph.nodes.find((node) => node.id === id)?.position;
}

function sameView(left: Viewport, right: Viewport): boolean {
  return left.zoom === right.zoom && Math.hypot(left.x - right.x, left.y - right.y) <= MOVED_PX;
}

function focusRowAt(canvas: HTMLElement | null, graph: MapGraph, at: XYPosition): void {
  const row = graph.nodes.find(({ position }) => position.x === at.x && position.y === at.y);
  if (row) focusCard(canvas, row.id);
}

function focusCard(canvas: HTMLElement | null, id: string): void {
  requestAnimationFrame(() => {
    canvas
      ?.querySelector<HTMLElement>(`[data-id="${CSS.escape(id)}"] :is(button, a)`)
      ?.focus({ preventScroll: true });
  });
}

function withLinksLit(
  graph: MapGraph,
  pointed: string | null,
): { nodes: MapNode[]; edges: Edge[] } {
  const lit = new Set<string>();
  const edges = graph.edges.map((edge) => {
    if (
      edge.type !== LINK_EDGE ||
      pointed === null ||
      (edge.source !== pointed && edge.target !== pointed)
    ) {
      return edge;
    }
    lit.add(edge.source);
    lit.add(edge.target);
    return { ...edge, className: cn(edge.className, "map-lit") };
  });
  if (lit.size === 0) return graph;
  const nodes = graph.nodes.map((node): MapNode =>
    lit.has(node.id) ? { ...node, className: "map-lit" } : node,
  );
  return { nodes, edges };
}
