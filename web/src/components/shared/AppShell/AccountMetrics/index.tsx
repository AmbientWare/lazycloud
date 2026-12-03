import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";

import { PanelErrorBoundary } from "@/components/shared/ErrorBoundary";
import { DrawerHeader } from "@/components/shared/DrawerHeader";
import { ShareBar } from "@/components/shared/ShareBar";
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet";
import { Skeleton } from "@/components/ui/skeleton";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { shareLabel } from "@/lib/format";
import { billingAccountQueryOptions } from "@/lib/queries/billing";
import { taskMetricsQueryOptions } from "@/lib/queries/tasks";
import { accountMetricsQueryOptions } from "@/lib/queries/account-metrics";
import { useWorkspace } from "@/lib/workspace-context";
import { cn } from "@/lib/utils";

import { ActivityPanel } from "./ActivityPanel";

const TASK_METRICS_HOURS = 24;

export function AccountMetricsDrawer({ onClose }: { onClose: () => void }) {
  return (
    <Sheet open onOpenChange={(open) => (open ? undefined : onClose())}>
      <SheetContent
        aria-describedby={undefined}
        aria-label="Account metrics"
        className="gap-0 bg-background max-sm:left-0 max-sm:right-0 max-sm:max-w-none max-sm:border-l-0 sm:max-w-2xl xl:max-w-3xl"
      >
        <DrawerHeader>
          <SheetTitle className="min-w-0 truncate">Account metrics</SheetTitle>
        </DrawerHeader>
        <div className="flex min-h-0 flex-1 flex-col gap-3 overflow-hidden p-3">
          <PanelErrorBoundary title="Could not display account metrics">
            <ReadingStrip />
          </PanelErrorBoundary>
          <PanelErrorBoundary title="Account activity could not be displayed">
            <ActivityPanel />
          </PanelErrorBoundary>
        </div>
      </SheetContent>
    </Sheet>
  );
}

function ReadingStrip() {
  const { workspace } = useWorkspace();
  const metrics = useQuery(accountMetricsQueryOptions());
  const billing = useQuery(billingAccountQueryOptions());
  const tasks = useQuery(taskMetricsQueryOptions(workspace.name, TASK_METRICS_HOURS));

  const held = metrics.data?.containers;
  const entitlements = billing.data?.entitlements;
  const usage = billing.data?.usage;

  return (
    <section
      aria-label="Account metrics"
      className="panel grid shrink-0 grid-cols-2 overflow-hidden rounded-md sm:grid-cols-4"
    >
      <Reading
        label="Containers"
        className="border-b border-r border-border sm:border-b-0"
        query={metrics}
        value={held ? held.running + held.pending : undefined}
        detail={
          held
            ? `${held.running.toLocaleString()} running · ${held.pending.toLocaleString()} pending`
            : undefined
        }
      />
      <ConcurrencyReading
        className="border-b border-border sm:border-b-0 sm:border-r"
        query={billing}
        pools={[
          {
            label: "CPU",
            used: usage?.concurrent_cpu_containers ?? 0,
            limit: entitlements?.max_concurrent_cpu_containers ?? 0,
          },
          {
            label: "GPU",
            used: usage?.concurrent_gpus ?? 0,
            limit: entitlements?.max_concurrent_gpus ?? 0,
          },
        ]}
      />
      <Reading
        label="Tasks · 24h"
        className="border-r border-border"
        query={tasks}
        value={tasks.data?.total}
        detail={
          tasks.data
            ? `${tasks.data.status_counts.succeeded.toLocaleString()} completed in ${workspace.name}`
            : undefined
        }
      />
      <Reading
        label="Failures · 24h"
        query={tasks}
        value={tasks.data?.status_counts.failed}
        tone={tasks.data && tasks.data.status_counts.failed > 0 ? "danger" : "neutral"}
        detail={
          tasks.data
            ? `${shareLabel(tasks.data.failure_rate)} of tasks in ${workspace.name}`
            : undefined
        }
      />
    </section>
  );
}

type ReadingQuery = {
  isPending: boolean;
  isError: boolean;
  error: Error | null;
};

function ReadingCell({
  label,
  query,
  className,
  children,
}: {
  label: string;
  query: ReadingQuery;
  className?: string;
  children: ReactNode;
}) {
  return (
    <div className={cn("min-w-0 px-4 py-3", className)}>
      <div className="micro-label truncate">{label}</div>
      <ContentTransition pending={query.isPending}>
        {query.isPending ? (
          <div className="mt-1.5 space-y-1.5" aria-hidden="true">
            <Skeleton className="h-4 w-14" />
            <Skeleton className="h-2.5 w-20" />
          </div>
        ) : query.isError ? (
          <>
            <div className="readout mt-1 truncate text-base text-destructive">Unavailable</div>
            <p
              className="mt-1 truncate text-2xs text-muted-foreground"
              title={query.error?.message}
            >
              {query.error?.message ?? "Could not load this metric"}
            </p>
          </>
        ) : (
          children
        )}
      </ContentTransition>
    </div>
  );
}

function Reading({
  label,
  value,
  detail,
  tone = "neutral",
  query,
  className,
}: {
  label: string;
  value?: number;
  detail?: ReactNode;
  tone?: "neutral" | "danger";
  query: ReadingQuery;
  className?: string;
}) {
  return (
    <ReadingCell label={label} query={query} className={className}>
      <div
        className={cn(
          "readout mt-1 truncate text-base",
          tone === "danger" ? "text-destructive" : "text-foreground",
        )}
      >
        {value?.toLocaleString() ?? "—"}
      </div>
      {detail ? <p className="mt-1 truncate text-2xs text-muted-foreground">{detail}</p> : null}
    </ReadingCell>
  );
}

function ConcurrencyReading({
  pools,
  query,
  className,
}: {
  pools: readonly { label: string; used: number; limit: number }[];
  query: ReadingQuery;
  className?: string;
}) {
  return (
    <ReadingCell label="Concurrency" query={query} className={className}>
      {pools.map((pool) => (
        <div className="mt-1.5 first:mt-1" key={pool.label}>
          <div className="flex items-baseline justify-between gap-2">
            <span className="micro-label shrink-0">{pool.label}</span>
            <span className="readout min-w-0 truncate text-base">
              {pool.used.toLocaleString()} / {pool.limit.toLocaleString()}
            </span>
          </div>
          {pool.limit > 0 ? (
            <ShareBar share={pool.used / pool.limit} tone="capacity" className="mt-1 w-full" />
          ) : null}
        </div>
      ))}
      <p className="mt-1 truncate text-2xs text-muted-foreground">Plan limits</p>
    </ReadingCell>
  );
}
