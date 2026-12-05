import { infiniteQueryOptions, mutationOptions, queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import { nextListCursor, LIST_PAGE_SIZE } from "@/lib/queries/infinite-list";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";

export function connectorPreviewQueryOptions(request: Schemas["ConnectorRequest"]) {
  return queryOptions({
    queryKey: [...accountQueryKeys.connectors(), "preview", request],
    queryFn: (): Promise<Schemas["ConnectorPreview"]> =>
      ok(api.POST("/v1/connectors/preview", { body: request })),
    staleTime: 0,
    retry: false,
  });
}

export function approveConnectorMutationOptions() {
  return mutationOptions({
    mutationFn: (approval: Schemas["ConnectorApproval"]): Promise<Schemas["ConnectorRedirect"]> =>
      ok(api.POST("/v1/connectors", { body: approval })),
  });
}

export function connectorsQueryOptions() {
  return infiniteQueryOptions({
    queryKey: [...accountQueryKeys.connectors(), "list"],
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/connectors", {
          params: { query: { limit: LIST_PAGE_SIZE, cursor: pageParam || undefined } },
        }),
      );
      return { data: page.connectors, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
  });
}

export async function removeConnector(connectorId: string): Promise<null> {
  await ok(
    api.DELETE("/v1/connectors/{connector}", { params: { path: { connector: connectorId } } }),
  );
  return null;
}
