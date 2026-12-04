import { createContext } from "react";

export type MapNodeClick = "framed" | "alreadyFramed";

export const MapFocusContext = createContext<(nodeId: string) => MapNodeClick>(
  () => "alreadyFramed",
);
