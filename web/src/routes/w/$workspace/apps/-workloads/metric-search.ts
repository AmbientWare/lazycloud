import { METRIC_RANGES, type MetricRange } from "@/lib/queries/metric-range";
import { pickOption } from "@/lib/utils";

export const DEFAULT_RANGE: MetricRange = "24h";

export type MetricSearch = { range?: MetricRange };

export function metricSearch(search: Record<string, unknown>): MetricSearch {
  return {
    range: pickOption(
      search.range,
      METRIC_RANGES.map(({ key }) => key),
    ),
  };
}
