import { useState } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { DisclosureChevron } from "@/components/shared/DisclosureChevron";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import type { Schemas } from "@/lib/api/client";
import { formatDuration, shortId } from "@/lib/format";
import { formatCostNanos } from "@/lib/money";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import {
  accountCostsQueryOptions,
  type UsageCostWindow,
  type UsageCostScope,
} from "@/lib/queries/usage";
import { CostComponents } from "./CostComponents";
import { DeletedMark } from "./DeletedMark";

type UsageCostRow = Schemas["UsageCostRow"];

export function UsageRows({
  window,
  scope,
  currency,
}: {
  window: UsageCostWindow;
  scope: UsageCostScope;
  currency: string;
}) {
  const { costs, rows, nextCursor } = useCostRows(window, scope);
  if (costs.isPending) return <RowsSkeleton rows={3} height="h-9" />;
  if (costs.isError && !costs.isFetchNextPageError)
    return <PanelError message={costs.error.message} />;
  if (!rows.length) return <PanelEmpty message="No usage in this period" className="py-4" />;
  return (
    <div className="content-transition min-w-0">
      <div
        aria-hidden="true"
        className="grid grid-cols-[minmax(0,1fr)_4.5rem_minmax(6rem,auto)] gap-3 border-b border-border/50 py-2 pl-9 pr-4 text-xs text-muted-foreground"
      >
        <span>
          {scope.category === "image-build"
            ? "Build"
            : scope.groupBy === "task"
              ? "Task / resource"
              : "Workload"}
        </span>
        <span className="text-right">Runtime</span>
        <span className="text-right">Cost</span>
      </div>
      {rows.map((row) => (
        <UsageRow key={rowKey(row)} row={row} window={window} scope={scope} currency={currency} />
      ))}
      <InfiniteScrollBoundary nextCursor={nextCursor} query={costs} resourceLabel="usage rows" />
    </div>
  );
}

function UsageRow({
  row,
  window,
  scope,
  currency,
}: {
  row: UsageCostRow;
  window: UsageCostWindow;
  scope: UsageCostScope;
  currency: string;
}) {
  const [open, setOpen] = useState(false);
  const tasks =
    open && scope.groupBy === "workload" && row.workload_id && row.workload_kind === "function";
  return (
    <details
      className="group/usage border-b border-border/40 last:border-b-0"
      onToggle={(event) => setOpen(event.currentTarget.open)}
    >
      <summary className="grid cursor-pointer list-none grid-cols-[minmax(0,1fr)_4.5rem_minmax(6rem,auto)] items-center gap-3 py-2.5 pl-5 pr-4 text-xs outline-none hover:bg-muted/25 focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring [&::-webkit-details-marker]:hidden">
        <span className="flex min-w-0 items-center gap-1.5">
          <DisclosureChevron className="group-open/usage:rotate-90 group-open/usage:text-brand" />
          <span className="truncate">{rowTitle(row)}</span>
          {row.image_id ? (
            <span className="font-mono shrink-0 text-muted-foreground">{row.image_id}</span>
          ) : null}
          {row.task_id && row.workload_name ? (
            <span className="font-mono shrink-0 text-muted-foreground">{shortId(row.task_id)}</span>
          ) : null}
          {row.workload_name && row.workload_deleted && !row.task_id ? (
            <DeletedMark noun="workload" />
          ) : null}
        </span>
        <span className="font-mono text-right tabular-nums text-muted-foreground">
          {runtime(row)}
        </span>
        <span className="font-mono text-right tabular-nums">
          {formatCostNanos(row.cost_nanos, currency)}
        </span>
      </summary>
      <div className="flex flex-wrap items-center justify-between gap-3 px-4 pb-3 pl-10">
        <CostComponents components={row.components} currency={currency} />
        {row.task_id && canView(row) ? <ViewTask row={row} taskId={row.task_id} /> : null}
      </div>
      {tasks ? (
        <UsageTasks
          window={window}
          scope={{
            groupBy: "task",
            appId: row.app_id,
            workspaceId: row.workspace_id,
            workloadId: row.workload_id,
          }}
          currency={currency}
        />
      ) : null}
    </details>
  );
}

function UsageTasks({
  window,
  scope,
  currency,
}: {
  window: UsageCostWindow;
  scope: UsageCostScope;
  currency: string;
}) {
  const { costs, rows, nextCursor } = useCostRows(window, scope);
  if (costs.isPending) return <RowsSkeleton rows={2} height="h-7" />;
  if (costs.isError && !costs.isFetchNextPageError)
    return <PanelError message={costs.error.message} />;
  if (!rows.length) return <PanelEmpty message="No tasks in this period" className="py-3" />;
  return (
    <div className="min-w-0 pb-2 pl-10">
      {rows.map((row) => (
        <div
          key={rowKey(row)}
          className="grid grid-cols-[minmax(0,1fr)_4.5rem_minmax(6rem,auto)_4.5rem] items-center gap-3 py-1.5 pr-4 text-xs"
        >
          {row.task_id ? (
            <span className="font-mono truncate text-muted-foreground">
              Task {shortId(row.task_id)}
            </span>
          ) : row.category === "network" ? (
            <span className="truncate text-muted-foreground">Network egress</span>
          ) : row.workload_kind === "function" ? (
            <span
              className="truncate text-muted-foreground"
              title="Container time no task used: starting up and staying warm."
            >
              Idle
            </span>
          ) : (
            <span className="truncate text-muted-foreground">{rowTitle(row)}</span>
          )}
          <span className="font-mono text-right tabular-nums text-muted-foreground">
            {runtime(row)}
          </span>
          <span className="font-mono text-right tabular-nums">
            {formatCostNanos(row.cost_nanos, currency)}
          </span>
          <span className="text-right">
            {row.task_id && canView(row) ? <ViewTask row={row} taskId={row.task_id} /> : null}
          </span>
        </div>
      ))}
      <InfiniteScrollBoundary nextCursor={nextCursor} query={costs} resourceLabel="tasks" />
    </div>
  );
}

function ViewTask({ row, taskId }: { row: UsageCostRow; taskId: string }) {
  return (
    <Link
      className="interactive-link text-xs text-brand"
      to="/w/$workspace/tasks/$taskId"
      params={{ workspace: row.workspace_name ?? "", taskId }}
    >
      View task
    </Link>
  );
}

function rowTitle(row: UsageCostRow): string {
  if (row.category === "image-build") {
    if (!row.image_build_id) return "Earlier builds";
    return row.image_id ? "Build of" : `Build ${shortId(row.image_build_id)}`;
  }
  if (row.workload_name) return row.workload_name;
  if (row.task_id) return `Task ${shortId(row.task_id)}`;
  return row.workload_id ? "Workload deleted" : "Compute";
}

function canView(row: UsageCostRow): boolean {
  return Boolean(row.workspace_name) && !row.workspace_deleted;
}

function runtime(row: UsageCostRow): string {
  const seconds = row.components.find((entry) => entry.component === "container_time")?.quantity;
  return seconds ? formatDuration(seconds * 1000) : "—";
}

export function useCostRows(window: UsageCostWindow, scope: UsageCostScope) {
  const costs = useInfiniteQuery(accountCostsQueryOptions(window, scope));
  const { items: rows, nextCursor } = selectInfiniteList(costs.data, costs.hasNextPage);
  return {
    costs,
    rows,
    nextCursor,
    currency: costs.data?.pages[0]?.currency ?? "USD",
  };
}

export function rowKey(row: UsageCostRow): string {
  return [
    row.workspace_id,
    row.app_id,
    row.workload_id,
    row.task_id,
    row.category,
    row.database_id,
    row.disk_id,
    row.volume_id,
    row.image_build_id,
  ].join("|");
}
