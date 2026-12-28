import { useInfiniteQuery, useQuery } from "@tanstack/react-query";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import { accountCostSeriesQueryOptions, accountCostsQueryOptions } from "@/lib/queries/usage";

import { readPlace, type UsagePlace } from "./place";
import type { UsageRange } from "./ranges";
import { componentCosts, type Section } from "./sections";
import { SpendChart, SpendChartSkeleton, SpendKey } from "./SpendChart";
import { UsagePath } from "./UsagePath";
import { UsageTable } from "./UsageTable";

export function UsageBreakdown({
  range,
  section,
  place,
}: {
  range: UsageRange;
  section: Section;
  place: UsagePlace;
}) {
  const { level, filter, groupBy } = readPlace(section, place);
  const series = useQuery(accountCostSeriesQueryOptions(range.window, range.bucket, filter));
  const costs = useInfiniteQuery(accountCostsQueryOptions(range.window, filter, groupBy));
  const { items: rows, nextCursor } = selectInfiniteList(costs.data, costs.hasNextPage);
  const currency = series.data?.currency ?? costs.data?.pages[0]?.currency ?? "USD";
  const parts = componentCosts(
    series.data
      ? series.data.intervals.flatMap((interval) => interval.components)
      : rows.flatMap((row) => row.components),
  );
  const empty = <PanelEmpty message={`No usage during ${range.caption}`} className="h-full" />;

  return (
    <>
      <div className="flex min-h-10 shrink-0 flex-wrap items-center justify-between gap-x-6 gap-y-1 px-3 py-2">
        <UsagePath section={section} place={place} names={rows[0]} />
        {series.data && parts.length > 1 ? <SpendKey parts={parts} currency={currency} /> : null}
      </div>
      <div className="h-40 shrink-0 border-b border-border px-3 pb-2">
        {series.data ? (
          series.data.sections.length > 0 ? (
            <SpendChart series={series.data} parts={parts} />
          ) : (
            empty
          )
        ) : series.isError ? (
          <ApiErrorNotice
            title="Could not load the chart"
            error={series.error}
            onRetry={() => void series.refetch()}
            retrying={series.isFetching}
          />
        ) : (
          <SpendChartSkeleton />
        )}
      </div>
      <div
        role="region"
        aria-label="Usage rows"
        tabIndex={0}
        className="min-h-0 flex-1 outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring lg:overflow-y-auto"
      >
        {costs.isPending || series.isPending ? (
          <RowsSkeleton rows={5} height="h-7" className="p-3" />
        ) : costs.isError && !costs.data ? (
          <ApiErrorNotice
            title="Could not load these costs"
            error={costs.error}
            onRetry={() => void costs.refetch()}
            retrying={costs.isFetching}
          />
        ) : rows.length > 0 ? (
          <>
            <UsageTable
              section={section}
              level={level}
              rows={rows}
              parts={parts}
              currency={currency}
            />
            <InfiniteScrollBoundary nextCursor={nextCursor} query={costs} resourceLabel="usage" />
          </>
        ) : series.data ? null : (
          empty
        )}
      </div>
    </>
  );
}
