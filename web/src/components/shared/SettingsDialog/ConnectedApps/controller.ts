import { useMemo, useRef, useState } from "react";
import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query";

import type { NextPageQuery } from "@/components/shared/InfiniteScrollBoundary";
import type { Schemas } from "@/lib/api/client";
import { connectorsQueryOptions, removeConnector } from "@/lib/queries/connectors";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import { asError } from "@/lib/utils";

type Connector = Schemas["Connector"];

type RemovalState =
  | { mode: "idle" }
  | { mode: "running"; connectorId: string }
  | { mode: "error"; connectorId: string; error: Error };

export type ConnectedAppsController = {
  connectors: readonly Connector[];
  isLoading: boolean;
  loadError: Error | null;
  nextCursor: string | undefined;
  nextPage: NextPageQuery;
  removingId: string | null;
  removalError: { connectorId: string; error: Error } | null;
  remove: (connector: Connector) => void;
};

export function useConnectedAppsController(): ConnectedAppsController {
  const queryClient = useQueryClient();
  const query = useInfiniteQuery(connectorsQueryOptions());
  const { items: connectors, nextCursor } = useMemo(
    () => selectInfiniteList(query.data, query.hasNextPage, (connector) => connector.id),
    [query.data, query.hasNextPage],
  );
  const [removal, setRemoval] = useState<RemovalState>({ mode: "idle" });
  const removing = useRef(false);

  const remove = (connector: Connector) => {
    if (removing.current) return;
    const connectorId = connector.id;
    removing.current = true;
    setRemoval({ mode: "running", connectorId });
    void removeConnector(connectorId)
      .then(() => queryClient.invalidateQueries({ queryKey: connectorsQueryOptions().queryKey }))
      .then(() => setRemoval({ mode: "idle" }))
      .catch((error: unknown) => {
        setRemoval({ mode: "error", connectorId, error: asError(error) });
      })
      .finally(() => {
        removing.current = false;
      });
  };

  return {
    connectors,
    isLoading: query.isPending,
    loadError: query.error,
    nextCursor,
    nextPage: query,
    removingId: removal.mode === "running" ? removal.connectorId : null,
    removalError: removal.mode === "error" ? removal : null,
    remove,
  };
}
