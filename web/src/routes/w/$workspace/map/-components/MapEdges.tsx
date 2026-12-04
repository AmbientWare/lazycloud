import { BaseEdge, type Edge, type EdgeProps, type EdgeTypes } from "@xyflow/react";

import { TRUNK_EDGE } from "./graph";

type TrunkEdge = Edge<{ points: [number, number][] }, typeof TRUNK_EDGE>;

function TrunkMapEdge({ data }: EdgeProps<TrunkEdge>) {
  if (!data) return null;
  return <BaseEdge path={`M ${data.points.map(([x, y]) => `${x} ${y}`).join(" L ")}`} />;
}

export const mapEdgeTypes = { [TRUNK_EDGE]: TrunkMapEdge } satisfies EdgeTypes;
