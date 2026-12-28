import { infiniteQueryOptions } from "@tanstack/react-query";

import { api, ok } from "@/lib/api/client";

import { nextListCursor } from "./infinite-list";
import { accountQueryKeys } from "./workspace-keys";

export function customDomainsQueryOptions() {
  return infiniteQueryOptions({
    queryKey: accountQueryKeys.domains(),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/domains", { params: { query: { cursor: pageParam || undefined } } }),
      );
      return { data: page.domains, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
    staleTime: 15_000,
  });
}

export function createCustomDomain(hostname: string) {
  return ok(api.POST("/v1/domains", { body: { hostname: hostname.trim() } }));
}

export function deleteCustomDomain(hostname: string) {
  return ok(api.DELETE("/v1/domains/{hostname}", { params: { path: { hostname } } }));
}
