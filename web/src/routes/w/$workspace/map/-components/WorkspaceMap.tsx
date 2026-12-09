import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  Background,
  BackgroundVariant,
  Controls,
  MiniMap,
  ReactFlow,
  type Edge,
  type ReactFlowInstance,
  type Viewport,
  type XYPosition,
} from "@xyflow/react";

import "@xyflow/react/dist/style.css";
import "../map.css";

import { cn, isEditableTarget } from "@/lib/utils";

import { MapFocusContext } from "./focus";
import {
  buildMapGraph,
  depthForZoom,
  MAX_FRAMED_ZOOM,
  DEPTH_ZOOM,
  fitZoom,
  FRAME_PADDING,
  LINK_EDGE,
  workspaceNodeId,
  type LinkData,
  type MapDepth,
  type MapNode,
  type Size,
  type WorkspaceContents,
} from "./graph";
import { mapEdgeTypes } from "./MapEdges";
import { mapNodeTypes } from "./MapNodes";

const MIN_ZOOM = 0.25;
const MAX_ZOOM = 2;
const GLIDE_MS = 600;
const REFIT_QUIET_MS = 500;
const VISIBLE_MARGIN = 16;
const CLICK_SLOP_PX = 4;
const OVERLAY_SELECTOR = '[role="dialog"], [role="menu"], [role="listbox"]';
const MAX_OFF_CENTER_SHARE = 0.2;

function glide(): { duration: number } {
  const reduced = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  return { duration: reduced ? 0 : GLIDE_MS };
}

export function WorkspaceMap(props: {
  contents: WorkspaceContents;
  depth: MapDepth;
  onDepthChange: (depth: MapDepth) => void;
}) {
  const panel = useRef<HTMLDivElement>(null);
  const [size, setSize] = useState<Size | null>(null);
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
      {size ? <MeasuredMap {...props} size={size} /> : null}
    </div>
  );
}

function MeasuredMap({
  contents,
  depth,
  onDepthChange,
  size,
}: {
  contents: WorkspaceContents;
  depth: MapDepth;
  onDepthChange: (depth: MapDepth) => void;
  size: Size;
}) {
  const [flow, setFlow] = useState<ReactFlowInstance<MapNode, Edge> | null>(null);
  const canvas = useRef<HTMLDivElement>(null);
  const workspaceId = workspaceNodeId(contents.workspace);
  const [opening] = useState(() => framed(contents, workspaceId, size));
  useLayoutEffect(() => {
    if (opening) onDepthChange(opening.depth);
  }, [opening, onDepthChange]);
  const graph = useMemo(() => buildMapGraph(contents, depth, size), [contents, depth, size]);
  const pointer = useRef<XYPosition | null>(null);
  const placed = useRef<Map<string, XYPosition> | null>(null);
  const framing = useRef<{ rootId: string; viewport: Viewport } | null>(null);
  const levelGlide = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const placedDepth = useRef(depth);
  const framedRoot = useRef<string | null>(null);
  const [dimOutside, setDimOutside] = useState<string | null>(null);
  const setFramedRoot = useCallback((rootId: string | null) => {
    framedRoot.current = rootId;
    setDimOutside(rootId);
  }, []);
  const moveStart = useRef<Viewport | null>(null);
  const hovered = useRef<string | null>(null);
  const holding = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  const frame = useCallback(
    (rootId: string) => {
      const bounds = canvas.current?.getBoundingClientRect();
      if (!flow || !bounds) return;
      const target = framed(contents, rootId, bounds);
      if (!target) return;
      setFramedRoot(rootId);
      if (target.depth === depth) {
        void flow.setViewport(target.viewport, glide());
        return;
      }
      framing.current = { rootId, viewport: target.viewport };
      onDepthChange(target.depth);
    },
    [contents, depth, flow, onDepthChange, setFramedRoot],
  );

  const settle = useCallback(() => {
    const root = framedRoot.current;
    const bounds = canvas.current?.getBoundingClientRect();
    if (root === null || !flow || !bounds) return;
    const box = boxOf(graph.nodes, root);
    if (
      box &&
      framed(contents, root, bounds)?.depth === depth &&
      settled(box, flow.getViewport(), bounds)
    ) {
      return;
    }
    frame(box ? root : "");
  }, [contents, depth, flow, frame, graph]);

  const [pointed, setPointed] = useState<string | null>(null);
  const [pointedGraph, setPointedGraph] = useState(graph);
  if (pointedGraph !== graph) {
    setPointedGraph(graph);
    if (pointed !== null && !graph.nodes.some((node) => node.id === pointed)) setPointed(null);
  }
  const shown = useMemo(() => {
    const dim = dimOutside !== null && dimOutside !== workspaceId ? dimOutside : null;
    const lit = new Set<string>();
    const linkedResources = new Map<string, Set<string>>();
    const edges = graph.edges.map((edge) => {
      const linked =
        edge.type === LINK_EDGE &&
        pointed !== null &&
        (edge.source === pointed || edge.target === pointed);
      if (linked) {
        lit.add(edge.source);
        lit.add(edge.target);
        const names = linkedResources.get(edge.target) ?? new Set<string>();
        for (const name of (edge.data as LinkData).resources) names.add(name);
        linkedResources.set(edge.target, names);
      }
      return {
        ...edge,
        className: cn(
          edge.className,
          linked && "map-lit",
          dim !== null && !within(edge.target, dim) && "map-dim",
        ),
      };
    });
    return {
      edges,
      nodes: graph.nodes.map((node): MapNode => {
        const className = cn(
          lit.has(node.id) && "map-lit",
          dim !== null && !within(node.id, dim) && "map-dim",
        );
        const linked = linkedResources.get(node.id)?.size;
        if (linked && node.type === "data") {
          return { ...node, className, data: { ...node.data, linked } };
        }
        if (linked && (node.type === "kind" || node.type === "more")) {
          return { ...node, className, data: { ...node.data, linked } };
        }
        return className ? { ...node, className } : node;
      }),
    };
  }, [workspaceId, dimOutside, graph, pointed]);

  const latestSettle = useRef(settle);
  const refit = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => {
    latestSettle.current = settle;
  }, [settle]);
  useEffect(
    () => () => {
      clearTimeout(refit.current);
      clearTimeout(levelGlide.current);
      clearTimeout(holding.current);
    },
    [],
  );
  const latestDepth = useRef(depth);
  useLayoutEffect(() => {
    latestDepth.current = depth;
  });
  const glideViewportWithNodes = useCallback(() => {
    const element = canvas.current;
    element?.toggleAttribute("data-hold", true);
    clearTimeout(holding.current);
    holding.current = setTimeout(() => element?.removeAttribute("data-hold"), GLIDE_MS + 100);
  }, []);
  const refitWhenQuiet = useCallback(() => {
    clearTimeout(refit.current);
    refit.current = setTimeout(() => latestSettle.current(), REFIT_QUIET_MS);
  }, []);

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
      frame("");
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [frame]);

  useLayoutEffect(() => {
    const bounds = canvas.current?.getBoundingClientRect();
    if (!flow || !bounds) return;
    const depth = latestDepth.current;
    const previous = placed.current;
    const next = new Map(graph.nodes.map((node) => [node.id, node.position]));
    placed.current = next;
    const sameLevel = placedDepth.current === depth;
    placedDepth.current = depth;
    canvas.current?.toggleAttribute("data-glide", sameLevel);
    const keepOnScreen = (nodeId: string): boolean => {
      const from = previous?.get(nodeId);
      const to = next.get(nodeId);
      if (!from || !to) return false;
      if (from.x !== to.x || from.y !== to.y) {
        const viewport = flow.getViewport();
        void flow.setViewport({
          x: viewport.x + (from.x - to.x) * viewport.zoom,
          y: viewport.y + (from.y - to.y) * viewport.zoom,
          zoom: viewport.zoom,
        });
      }
      return true;
    };

    if (framing.current) {
      const { rootId, viewport: target } = framing.current;
      framing.current = null;
      if (!keepOnScreen(rootId || workspaceId)) {
        void flow.setViewport(target);
        return;
      }
      clearTimeout(levelGlide.current);
      levelGlide.current = setTimeout(() => {
        levelGlide.current = undefined;
      }, GLIDE_MS + 100);
      void flow.setViewport(target, glide());
      return;
    }
    if (!previous) {
      setFramedRoot(workspaceId);
      return;
    }
    if (sameLevel) {
      const hoveredId = hovered.current;
      if (hoveredId && previous.has(hoveredId) && next.has(hoveredId)) {
        clearTimeout(refit.current);
        glideViewportWithNodes();
        keepOnScreen(hoveredId);
        return;
      }
      refitWhenQuiet();
      return;
    }

    const pointerAt = flow.screenToFlowPosition(
      pointer.current ?? { x: bounds.left + bounds.width / 2, y: bounds.top + bounds.height / 2 },
    );
    let nearestId: string | null = null;
    let nearest = Infinity;
    for (const [id, from] of previous) {
      if (!next.has(id)) continue;
      const distance = Math.hypot(from.x - pointerAt.x, from.y - pointerAt.y);
      if (distance < nearest) {
        nearest = distance;
        nearestId = id;
      }
    }
    if (nearestId) keepOnScreen(nearestId);
  }, [flow, graph, workspaceId, glideViewportWithNodes, refitWhenQuiet, setFramedRoot]);

  return (
    <MapFocusContext.Provider value={frame}>
      <div
        ref={canvas}
        className="size-full"
        onPointerMove={(event) => {
          pointer.current = { x: event.clientX, y: event.clientY };
        }}
        onPointerLeave={() => {
          pointer.current = null;
        }}
        onFocus={(event) => {
          const node = event.target.closest(".react-flow__node");
          setPointed(node?.getAttribute("data-id") ?? null);
        }}
        onBlur={() => setPointed(null)}
      >
        <ReactFlow
          className="workspace-map"
          forceColorMode="dark"
          nodes={shown.nodes}
          edges={shown.edges}
          nodeTypes={mapNodeTypes}
          edgeTypes={mapEdgeTypes}
          defaultViewport={opening?.viewport}
          onInit={setFlow}
          onNodeMouseEnter={(_, node) => {
            hovered.current = node.id;
            setPointed(node.id);
          }}
          onNodeMouseLeave={() => {
            hovered.current = null;
            setPointed(null);
            refitWhenQuiet();
          }}
          onPaneClick={() => frame("")}
          onMoveStart={(_, viewport) => {
            moveStart.current = viewport;
          }}
          onMove={(event, viewport) => {
            const movedByPerson = event !== null;
            if (movedByPerson && movedPastAClick(moveStart.current, viewport)) {
              setFramedRoot(null);
            }
            if (movedByPerson) {
              canvas.current?.removeAttribute("data-hold");
              clearTimeout(levelGlide.current);
              levelGlide.current = undefined;
            }
            const glidingBetweenLevels = levelGlide.current !== undefined;
            if (!glidingBetweenLevels) onDepthChange(depthForZoom(viewport.zoom));
          }}
          minZoom={MIN_ZOOM}
          maxZoom={MAX_ZOOM}
          nodesDraggable={false}
          nodesConnectable={false}
          nodesFocusable={false}
          edgesFocusable={false}
          elementsSelectable={false}
          onlyRenderVisibleElements
          proOptions={{ hideAttribution: true }}
          ariaLabelConfig={{ "controls.fitView.ariaLabel": "Fit view (F)" }}
          aria-label="Workspace map of apps, workloads, containers and data"
        >
          <Background variant={BackgroundVariant.Dots} gap={24} />
          <Controls
            showInteractive={false}
            onFitView={() => frame("")}
            aria-label="Map controls. Press F to fit."
          />
          <MiniMap pannable zoomable className="max-md:hidden" style={{ width: 112, height: 80 }} />
        </ReactFlow>
      </div>
    </MapFocusContext.Provider>
  );
}

function movedPastAClick(start: Viewport | null, viewport: Viewport): boolean {
  return (
    start !== null &&
    (viewport.zoom !== start.zoom ||
      Math.hypot(viewport.x - start.x, viewport.y - start.y) > CLICK_SLOP_PX)
  );
}

type Box = { x: number; y: number; width: number; height: number };

function framed(
  contents: WorkspaceContents,
  rootId: string,
  canvas: Size,
): { depth: MapDepth; viewport: Viewport } | null {
  const levels: { depth: MapDepth; floor: number }[] = [
    { depth: 3, floor: DEPTH_ZOOM[3] },
    { depth: 2, floor: DEPTH_ZOOM[2] },
    { depth: 1, floor: MIN_ZOOM },
  ];
  for (const { depth, floor } of levels) {
    const box = boxOf(buildMapGraph(contents, depth, canvas).nodes, rootId);
    if (!box) return null;
    const fit = fitZoom(canvas, box.width, box.height);
    if (fit < floor && depth !== 1) continue;
    const zoom = Math.min(Math.max(fit, floor), MAX_FRAMED_ZOOM[depth]);
    const height = box.height * zoom;
    return {
      depth,
      viewport: {
        x: canvas.width / 2 - (box.x + box.width / 2) * zoom,
        y:
          height > canvas.height - FRAME_PADDING * 2
            ? FRAME_PADDING - box.y * zoom
            : (canvas.height - height) / 2 - box.y * zoom,
        zoom,
      },
    };
  }
  return null;
}

function settled(box: Box, viewport: Viewport, canvas: Size): boolean {
  const left = box.x * viewport.zoom + viewport.x;
  const top = box.y * viewport.zoom + viewport.y;
  const width = box.width * viewport.zoom;
  const height = box.height * viewport.zoom;
  return (
    left >= VISIBLE_MARGIN &&
    top >= VISIBLE_MARGIN &&
    left + width <= canvas.width - VISIBLE_MARGIN &&
    top + height <= canvas.height - VISIBLE_MARGIN &&
    Math.abs(left + width / 2 - canvas.width / 2) <= canvas.width * MAX_OFF_CENTER_SHARE &&
    Math.abs(top + height / 2 - canvas.height / 2) <= canvas.height * MAX_OFF_CENTER_SHARE
  );
}

function within(nodeId: string, rootId: string): boolean {
  return rootId === "" || nodeId === rootId || nodeId.startsWith(`${rootId}/`);
}

function boxOf(nodes: MapNode[], rootId: string): Box | null {
  let left = Infinity;
  let top = Infinity;
  let right = -Infinity;
  let bottom = -Infinity;
  for (const node of nodes) {
    if (!within(node.id, rootId)) continue;
    left = Math.min(left, node.position.x);
    top = Math.min(top, node.position.y);
    right = Math.max(right, node.position.x + (node.width ?? 0));
    bottom = Math.max(bottom, node.position.y + (node.height ?? 0));
  }
  return left === Infinity ? null : { x: left, y: top, width: right - left, height: bottom - top };
}
