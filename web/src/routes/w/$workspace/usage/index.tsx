import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { RangeControl } from "@/components/shared/RangeControl";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { accountCostSeriesQueryOptions } from "@/lib/queries/usage";
import { pickOption, pickText } from "@/lib/utils";

import type { UsagePlace } from "./-components/place";
import {
  usageRange,
  usageRangeKeys,
  usageRangeOptions,
  type UsageRangeKey,
} from "./-components/ranges";
import { SECTION_KEYS } from "./-components/sections";
import { SectionTabs, SectionTabsSkeleton } from "./-components/SectionTabs";
import { SpendTotals } from "./-components/SpendTotals";
import { UsageBreakdown } from "./-components/UsageBreakdown";

type UsageSearch = UsagePlace & { range: UsageRangeKey };

export const Route = createFileRoute("/w/$workspace/usage/")({
  validateSearch: (search: Record<string, unknown>): UsageSearch => ({
    range: pickOption(search.range, usageRangeKeys) ?? "month",
    section: pickOption(search.section, SECTION_KEYS),
    workspaceId: pickText(search.workspaceId),
    appId: pickText(search.appId),
    workloadId: pickText(search.workloadId),
  }),
  component: UsagePage,
  errorComponent: RouteErrorFallback,
});

function UsagePage() {
  const search = Route.useSearch();
  const navigate = Route.useNavigate();
  const range = useMemo(() => usageRange(search.range, new Date()), [search.range]);
  const bill = useQuery(accountCostSeriesQueryOptions(range.window, range.bucket));
  const used = bill.data?.sections.map((total) => total.section) ?? [];
  const sections = SECTION_KEYS.filter((key) => used.includes(key) || key === search.section);
  const section = search.section ?? sections[0];

  return (
    <WorkspacePage
      title="Usage"
      actions={
        <RangeControl
          options={usageRangeOptions}
          value={range.key}
          onChange={(next) =>
            void navigate({ search: (current) => ({ ...current, range: next }), replace: true })
          }
        />
      }
      headerDetails={bill.data || bill.isPending ? <SpendTotals series={bill.data} /> : undefined}
      contentClassName="overflow-y-auto lg:overflow-hidden"
    >
      <div className="panel flex min-h-full flex-col lg:h-full">
        {bill.data ? (
          section ? (
            <SectionTabs sections={sections} selected={section} series={bill.data} />
          ) : (
            <PanelEmpty message={`No usage during ${range.caption}`} className="flex-1" />
          )
        ) : bill.isError ? (
          <ApiErrorNotice
            title="Could not load the bill"
            error={bill.error}
            onRetry={() => void bill.refetch()}
            retrying={bill.isFetching}
            className="border-b border-border"
          />
        ) : (
          <SectionTabsSkeleton />
        )}
        {section ? <UsageBreakdown range={range} section={section} place={search} /> : null}
      </div>
    </WorkspacePage>
  );
}
