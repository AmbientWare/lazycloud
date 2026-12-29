import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";

import { LIST_PAGE_SIZE, nextListCursor } from "./infinite-list";
import { metricRefreshMs, metricWindow, type MetricRange } from "./metric-range";
import { accountQueryKeys } from "./workspace-keys";

export type UsageCostWindow = {
  start: string;
  end: string;
};

export type UsageCostFilter = {
  section?: Schemas["UsageCostSection"];
  workspace_id?: string;
  app_id?: string;
  workload_id?: string;
  without_app?: boolean;
};

export function accountCostsQueryOptions(
  window: UsageCostWindow,
  filter: UsageCostFilter,
  groupBy: Schemas["UsageCostGroup"],
) {
  return infiniteQueryOptions({
    queryKey: accountQueryKeys.usage.costs({ ...window, ...filter, groupBy }),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/billing/costs", {
          params: {
            query: {
              ...window,
              ...filter,
              group_by: groupBy,
              limit: LIST_PAGE_SIZE,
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
  filter: UsageCostFilter = {},
) {
  return queryOptions({
    queryKey: accountQueryKeys.usage.series({ ...window, ...filter, bucket }),
    queryFn: () =>
      ok(
        api.GET("/v1/billing/cost-series", {
          params: { query: { ...window, ...filter, bucket } },
        }),
      ),
    staleTime: 30_000,
  });
}

/** What the signed-in account paid for the workload; nothing for one another account pays for. */
export function workloadCostQueryOptions(workloadId: string, range: MetricRange) {
  return queryOptions({
    queryKey: accountQueryKeys.usage.workload(workloadId, range),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/billing/cost-series", {
          params: {
            query: {
              start: metricWindow(range).start,
              end: new Date().toISOString(),
              workload_id: workloadId,
              bucket: "day",
            },
          },
          signal,
        }),
      ),
    staleTime: metricRefreshMs(range),
  });
}

export function calendarMonthWindow(at: Date): UsageCostWindow {
  const start = new Date(Date.UTC(at.getUTCFullYear(), at.getUTCMonth(), 1));
  const end = new Date(Date.UTC(at.getUTCFullYear(), at.getUTCMonth() + 1, 1));
  return { start: start.toISOString(), end: end.toISOString() };
}
