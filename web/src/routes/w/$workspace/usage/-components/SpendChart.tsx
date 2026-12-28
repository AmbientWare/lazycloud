import { Bar, BarChart, CartesianGrid, XAxis, YAxis } from "recharts";

import { ChartContainer, ChartTooltip, axisStyle } from "@/components/ui/chart";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { formatCompactCostNanos, formatCostNanos, NANOS_PER_DOLLAR } from "@/lib/money";

import { intervalLabel } from "./ranges";
import { componentCosts, COMPONENTS, type ComponentCost } from "./sections";

const TICKS = 4;

type CostSeries = Schemas["UsageCostSeries"];

export function SpendChart({ series, parts }: { series: CostSeries; parts: ComponentCost[] }) {
  const { currency, bucket } = series;
  const data = series.intervals.map((interval) => {
    const costs = componentCosts(interval.components);
    return {
      started_at: interval.started_at,
      cost: interval.cost_nanos,
      costs,
      ...Object.fromEntries(costs.map(({ component, cost }) => [component, cost])),
    };
  });
  const free = series.cost_nanos === 0;
  const highest = Math.max(...data.map((interval) => interval.cost)) / NANOS_PER_DOLLAR;
  const tickDigits = free
    ? 2
    : Math.min(9, Math.max(2, 1 - Math.floor(Math.log10(highest / (TICKS - 1)))));

  return (
    <ChartContainer
      config={COMPONENTS}
      className="content-transition aspect-auto h-full w-full"
      aria-label="Cost over time by component"
    >
      <BarChart data={data} margin={{ top: 8, right: 0, bottom: 0, left: 0 }}>
        <CartesianGrid stroke="var(--border)" vertical={false} />
        <XAxis
          {...axisStyle}
          dataKey="started_at"
          tickFormatter={(value: string) => intervalLabel(value, bucket)}
          minTickGap={20}
          tickMargin={8}
        />
        <YAxis
          {...axisStyle}
          dataKey="cost"
          domain={free ? [0, NANOS_PER_DOLLAR] : [0, "auto"]}
          ticks={free ? [0, NANOS_PER_DOLLAR / 2, NANOS_PER_DOLLAR] : undefined}
          tickCount={TICKS}
          width="auto"
          tickFormatter={(value: number | string) =>
            formatCostNanos(Number(value) || 0, currency, tickDigits)
          }
        />
        <ChartTooltip
          cursor={{ fill: "var(--accent)", opacity: 0.5 }}
          content={({ active, label }) => {
            const interval = data.find((row) => row.started_at === label);
            if (!active || !interval) return null;
            return (
              <dl className="grid min-w-48 gap-1.5 border border-border bg-popover px-2.5 py-2 text-xs shadow-lg">
                <div className="flex justify-between gap-6">
                  <dt className="text-muted-foreground">
                    {intervalLabel(interval.started_at, bucket)} UTC
                  </dt>
                  <dd className="font-mono font-medium tabular-nums">
                    {formatCostNanos(interval.cost, currency)}
                  </dd>
                </div>
                {interval.costs.map((part) => (
                  <ComponentAmount key={part.component} part={part} currency={currency} spread />
                ))}
              </dl>
            );
          }}
        />
        {parts.map(({ component }) => (
          <Bar
            key={component}
            dataKey={component}
            stackId="spend"
            fill={COMPONENTS[component].color}
            stroke="var(--card)"
            strokeWidth={1}
            maxBarSize={36}
            isAnimationActive={false}
          />
        ))}
      </BarChart>
    </ChartContainer>
  );
}

export function SpendKey({ parts, currency }: { parts: ComponentCost[]; currency: string }) {
  return (
    <dl
      aria-label="Cost by component"
      className="content-transition flex flex-wrap gap-x-5 gap-y-1 text-xs"
    >
      {parts.map((part) => (
        <ComponentAmount key={part.component} part={part} currency={currency} />
      ))}
    </dl>
  );
}

function ComponentAmount({
  part: { component, cost },
  currency,
  spread = false,
}: {
  part: ComponentCost;
  currency: string;
  spread?: boolean;
}) {
  const { label, color } = COMPONENTS[component];
  return (
    <div className={spread ? "flex justify-between gap-6" : "flex gap-2"}>
      <dt className="flex items-center gap-1.5 text-muted-foreground">
        <span aria-hidden="true" className="size-2 shrink-0" style={{ background: color }} />
        {label}
      </dt>
      <dd className="font-mono tabular-nums" title={formatCostNanos(cost, currency)}>
        {formatCompactCostNanos(cost, currency)}
      </dd>
    </div>
  );
}

export function SpendChartSkeleton() {
  return (
    <div className="flex h-full items-end gap-1 pb-6 pl-12 pt-2" aria-hidden="true">
      {[38, 62, 24, 80, 46, 70, 33, 55, 28, 64].map((height, index) => (
        <Skeleton key={index} className="min-w-0 flex-1" style={{ height: `${height}%` }} />
      ))}
    </div>
  );
}
