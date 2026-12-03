import { queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import { RANGE_LABELS } from "@/lib/format";

import { accountQueryKeys, criticalLiveQueryMeta } from "./workspace-keys";

export function accountMetricsQueryOptions() {
  return queryOptions({
    queryKey: accountQueryKeys.metrics.summary(),
    queryFn: () => ok(api.GET("/v1/me/metrics")),
    meta: criticalLiveQueryMeta,
  });
}

export type AccountActivityRange = "6h" | "24h" | "7d";

export const accountActivityRanges = {
  "6h": { label: RANGE_LABELS["6h"], spanSeconds: 6 * 3600, windowSeconds: 900 },
  "24h": { label: RANGE_LABELS["24h"], spanSeconds: 24 * 3600, windowSeconds: 3600 },
  "7d": { label: RANGE_LABELS["7d"], spanSeconds: 7 * 24 * 3600, windowSeconds: 6 * 3600 },
} as const satisfies Record<
  AccountActivityRange,
  { label: string; spanSeconds: number; windowSeconds: number }
>;

export function accountActivityQueryOptions(options: {
  measure: Schemas["ActivityMeasure"];
  range: AccountActivityRange;
  limit: number;
}) {
  const { measure, range, limit } = options;
  const { spanSeconds, windowSeconds } = accountActivityRanges[range];
  return queryOptions({
    queryKey: accountQueryKeys.metrics.activity({ measure, range, limit }),
    queryFn: () =>
      ok(
        api.GET("/v1/me/activity", {
          params: {
            query: {
              measure,
              window_seconds: windowSeconds,
              start: new Date(Date.now() - spanSeconds * 1000).toISOString(),
              limit,
            },
          },
        }),
      ),
    staleTime: 30_000,
    meta: criticalLiveQueryMeta,
  });
}
