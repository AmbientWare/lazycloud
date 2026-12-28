import { createContext } from "react";

export type MapActions = {
  fit: () => void;
  closeAll: () => void;
  toggle: (nodeId: string) => void;
  showMore: (ownerId: string, moreId: string) => void;
};

export const MapActionsContext = createContext<MapActions>({
  fit: () => {},
  closeAll: () => {},
  toggle: () => {},
  showMore: () => {},
});
