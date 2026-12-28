import { BaseEdge, getBezierPath, type Edge, type EdgeProps, type EdgeTypes } from "@xyflow/react";

import { LINK_EDGE, TRUNK_EDGE } from "./layout";

type TrunkEdge = Edge<{ points: [number, number][] }, typeof TRUNK_EDGE>;

function TrunkMapEdge({ data }: EdgeProps<TrunkEdge>) {
  if (!data) return null;
  return <BaseEdge path={`M ${data.points.map(([x, y]) => `${x} ${y}`).join(" L ")}`} />;
}

function LinkMapEdge(props: EdgeProps) {
  const [path] = getBezierPath(props);
  return <BaseEdge path={path} />;
}

export const mapEdgeTypes = {
  [TRUNK_EDGE]: TrunkMapEdge,
  [LINK_EDGE]: LinkMapEdge,
} satisfies EdgeTypes;
