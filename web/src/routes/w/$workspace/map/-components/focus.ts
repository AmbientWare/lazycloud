import { createContext } from "react";

export const MapFocusContext = createContext<(nodeId: string) => void>(() => {});
