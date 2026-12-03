import { useQuery } from "@tanstack/react-query";
import { Bar, BarChart, CartesianGrid, XAxis, YAxis } from "recharts";

import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { ChartContainer, ChartTooltip } from "@/components/ui/chart";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { formatCostNanos, NANOS_PER_DOLLAR } from "@/lib/money";
import { accountCostSeriesQueryOptions, type UsageCostWindow } from "@/lib/queries/usage";

import { intervalLabel } from "./ranges";
import { BILLED_DIMENSIONS, COST_DIMENSIONS } from "./cost-colors";

type BilledDimension = Schemas["BilledDimension"];

type Interval = Record<BilledDimension, number> & {
  started_at: string;
  cost: number;
  dimensions: { dimension: BilledDimension; cost_nanos: number }[];
};

export function SpendChart({
  window,
  bucket,
  caption,
}: {
  window: UsageCostWindow;
  bucket: Schemas["UsageCostBucket"];
  caption: string;
}) {
  const series = useQuery(accountCostSeriesQueryOptions(window, bucket));

  if (series.isPending) {
    return <ChartSkeleton />;
  }
  if (series.isError) {
    return <PanelError message={series.error.message} layout="centered" />;
  }
  if (!series.data.intervals.some((interval) => interval.dimensions.length > 0)) {
    return <PanelEmpty message={`No usage during ${caption}`} className="h-full" />;
  }

  const currency = series.data.currency;
  const data: Interval[] = series.data.intervals.map((interval) => {
    const row: Interval = {
      started_at: interval.started_at,
      cost: interval.cost_nanos,
      dimensions: interval.dimensions,
      compute_runtime: 0,
      volume_storage: 0,
      disk: 0,
      network_egress: 0,
    };
    for (const total of interval.dimensions) row[total.dimension] = total.cost_nanos;
    return row;
  });

  return (
    <ChartContainer
      config={COST_DIMENSIONS}
      className="content-transition aspect-auto h-full w-full"
      aria-label="Spend over time by category"
    >
      <BarChart data={data} margin={{ top: 8, right: 8, bottom: 0, left: 0 }}>
        <CartesianGrid stroke="var(--border)" vertical={false} />
        <XAxis
          dataKey="started_at"
          tickFormatter={(value: string) => intervalLabel(value, bucket)}
          stroke="var(--muted-foreground)"
          tickLine={false}
          axisLine={false}
          minTickGap={20}
          tickMargin={8}
          tick={{ fontSize: 11 }}
        />
        <YAxis
          dataKey="cost"
          domain={series.data.cost_nanos === 0 ? [0, NANOS_PER_DOLLAR] : [0, "auto"]}
          ticks={
            series.data.cost_nanos === 0 ? [0, NANOS_PER_DOLLAR / 2, NANOS_PER_DOLLAR] : undefined
          }
          stroke="var(--muted-foreground)"
          tickLine={false}
          axisLine={false}
          width={62}
          tick={{ fontSize: 11 }}
          tickFormatter={(value: number | string) => formatCostNanos(Number(value) || 0)}
        />
        <ChartTooltip
          cursor={{ fill: "var(--accent)", opacity: 0.5 }}
          content={({ active, label }) => {
            const interval = data.find((row) => row.started_at === label);
            if (!active || !interval) return null;
            return (
              <div className="grid min-w-48 gap-2 rounded-md border border-border/50 bg-popover px-2.5 py-2 text-xs shadow-lg">
                <p className="text-muted-foreground">
                  {intervalLabel(interval.started_at, bucket)} UTC
                </p>
                <IntervalBreakdown
                  cost={interval.cost}
                  dimensions={interval.dimensions}
                  currency={currency}
                />
              </div>
            );
          }}
        />
        {BILLED_DIMENSIONS.map((dimension) => (
          <Bar
            key={dimension}
            dataKey={dimension}
            name={COST_DIMENSIONS[dimension].label}
            stackId="spend"
            fill={`var(--color-${dimension})`}
            maxBarSize={26}
            isAnimationActive={false}
          />
        ))}
      </BarChart>
    </ChartContainer>
  );
}

function IntervalBreakdown({
  cost,
  dimensions,
  currency,
}: {
  cost: number;
  dimensions: Interval["dimensions"];
  currency: string;
}) {
  return (
    <div className="flex flex-1 flex-col gap-1">
      <div className="flex items-center justify-between gap-6 leading-none">
        <span className="text-muted-foreground">Cost</span>
        <span className="font-mono font-medium tabular-nums text-foreground">
          {formatCostNanos(cost, currency)}
        </span>
      </div>
      {dimensions.map((total) => (
        <div
          key={total.dimension}
          className="flex items-center justify-between gap-6 leading-none text-muted-foreground"
        >
          <span className="flex items-center gap-1.5">
            <span
              aria-hidden="true"
              className="size-2 shrink-0 rounded-xs"
              style={{ backgroundColor: COST_DIMENSIONS[total.dimension].color }}
            />
            {COST_DIMENSIONS[total.dimension].label}
          </span>
          <span className="font-mono tabular-nums">
            {formatCostNanos(total.cost_nanos, currency)}
          </span>
        </div>
      ))}
    </div>
  );
}

function ChartSkeleton() {
  return (
    <div className="flex h-full min-h-0 items-end gap-1 px-4 pb-6 pt-4" aria-hidden="true">
      {[38, 62, 24, 80, 46, 70, 33, 55, 28, 64].map((height, index) => (
        <Skeleton key={index} className="min-w-0 flex-1" style={{ height: `${height}%` }} />
      ))}
    </div>
  );
}
