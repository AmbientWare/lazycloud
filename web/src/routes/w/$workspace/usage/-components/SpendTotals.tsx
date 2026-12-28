import type { ReactNode } from "react";

import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { formatCostNanos } from "@/lib/money";

export function SpendTotals({ series }: { series: Schemas["UsageCostSeries"] | undefined }) {
  return (
    <section aria-label="Spend">
      <dl className="flex flex-wrap items-end gap-x-8 gap-y-2">
        <Total label="Usage cost">
          {series ? (
            <span className="content-transition readout block text-figure">
              {formatCostNanos(series.cost_nanos, series.currency)}
            </span>
          ) : (
            <Skeleton className="h-6 w-28" />
          )}
        </Total>
        <Total label="Covered by subscription credits">
          {series ? (
            <span className="content-transition font-mono block text-sm tabular-nums">
              {formatCostNanos(series.subscription_credit_nanos, series.currency)}
            </span>
          ) : (
            <Skeleton className="h-5 w-20" />
          )}
        </Total>
      </dl>
    </section>
  );
}

function Total({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div>
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className="mt-1">{children}</dd>
    </div>
  );
}
