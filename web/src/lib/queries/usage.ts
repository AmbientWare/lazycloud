import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";

import { nextListCursor } from "./infinite-list";
import { accountQueryKeys } from "./workspace-keys";

export type UsageCostWindow = {
  start: string;
  end: string;
};

export type UsageCostScope = {
  groupBy: Schemas["UsageCostGroup"];
  appId?: string;
  workspaceId?: string;
  workloadId?: string;
  category?: Schemas["UsageCostCategory"];
  limit?: number;
};

export function accountCostsQueryOptions(window: UsageCostWindow, scope: UsageCostScope) {
  const { groupBy, appId, workspaceId, workloadId, category, limit = 50 } = scope;
  return infiniteQueryOptions({
    queryKey: accountQueryKeys.usage.costs({
      start: window.start,
      end: window.end,
      groupBy,
      appId: appId ?? null,
      workspaceId: workspaceId ?? null,
      workloadId: workloadId ?? null,
      category: category ?? null,
    }),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/billing/costs", {
          params: {
            query: {
              start: window.start,
              end: window.end,
              group_by: groupBy,
              limit,
              app_id: appId,
              workspace_id: workspaceId,
              workload_id: workloadId,
              category,
              cursor: pageParam || undefined,
            },
          },
        }),
      );
      return { data: page.rows, next: page.next_cursor ?? "", currency: page.currency };
    },
    getNextPageParam: nextListCursor,
    staleTime: 30_000,
    retry: false,
  });
}

export function accountCostSeriesQueryOptions(
  window: UsageCostWindow,
  bucket: Schemas["UsageCostBucket"],
) {
  return queryOptions({
    queryKey: accountQueryKeys.usage.series({ start: window.start, end: window.end, bucket }),
    queryFn: () =>
      ok(
        api.GET("/v1/billing/cost-series", {
          params: { query: { start: window.start, end: window.end, bucket } },
        }),
      ),
    staleTime: 30_000,
  });
}

export function calendarMonthWindow(at: Date): UsageCostWindow {
  const start = new Date(Date.UTC(at.getUTCFullYear(), at.getUTCMonth(), 1));
  const end = new Date(Date.UTC(at.getUTCFullYear(), at.getUTCMonth() + 1, 1));
  return { start: start.toISOString(), end: end.toISOString() };
}
