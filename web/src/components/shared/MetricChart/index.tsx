import type { ReactNode } from "react";
import { Area, Bar, CartesianGrid, ComposedChart, Line, XAxis, YAxis } from "recharts";

import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
  ChartTooltipContent,
  ChartTooltipRow,
  axisStyle,
  emptyAxis,
  formatChartValue,
  type ChartConfig,
} from "@/components/ui/chart";
import { cn } from "@/lib/utils";

type MetricRow = { label: string };

export type MetricSeries<Row extends MetricRow> = {
  key: Exclude<keyof Row & string, "label">;
  label: string;
  color: string;
  shape: "area" | "line" | "dashed" | "bar";
};

export function MetricChart<Row extends MetricRow>({
  title,
  rows,
  series,
  format,
  ticks,
  readout,
  empty,
  compact = false,
}: {
  title: string;
  rows: Row[];
  series: MetricSeries<Row>[];
  format: (value: number) => string;
  /** The axis drawn while there is nothing to plot. */
  ticks: number[];
  readout?: ReactNode;
  empty?: string;
  /** Leaves out the legend, for a chart whose readout names its series. */
  compact?: boolean;
}) {
  const config: ChartConfig = Object.fromEntries(
    series.map(({ key, label, color }) => [key, { label, color }]),
  );
  const plotted = rows.some((row) => series.some(({ key }) => typeof row[key] === "number"));

  return (
    <section className="min-w-0 space-y-2" aria-label={title}>
      <div className="flex items-baseline justify-between gap-2">
        <h3 className="shrink-0 text-xs font-medium text-muted-foreground">{title}</h3>
        {readout ? (
          <div className="font-mono min-w-0 truncate text-xs tabular-nums text-foreground">
            {readout}
          </div>
        ) : null}
      </div>
      <ChartContainer
        config={config}
        className={cn("aspect-auto w-full", compact ? "h-24" : "h-44")}
        empty={empty}
      >
        <ComposedChart
          data={rows}
          syncId="metrics"
          syncMethod="value"
          margin={{ top: 8, right: 8, bottom: compact ? 0 : 4, left: 0 }}
        >
          <CartesianGrid stroke="var(--border)" vertical={false} />
          <XAxis {...axisStyle} dataKey="label" minTickGap={28} tickMargin={compact ? 4 : 8} />
          <YAxis
            {...axisStyle}
            width={compact ? 62 : 76}
            tickCount={compact ? 3 : 5}
            {...emptyAxis(!plotted, compact ? [ticks[0], ticks[ticks.length - 1]] : ticks)}
            tickFormatter={(value: number | string) => formatChartValue(value, format)}
          />
          <ChartTooltip
            content={
              <ChartTooltipContent
                formatter={(value, name) => (
                  <ChartTooltipRow name={name} value={formatChartValue(value, format)} />
                )}
              />
            }
          />
          {series.map((one) => plot(rows, one))}
          {compact ? null : <ChartLegend content={<ChartLegendContent />} />}
        </ComposedChart>
      </ChartContainer>
    </section>
  );
}

function plot<Row extends MetricRow>(rows: Row[], { key, label, shape }: MetricSeries<Row>) {
  const color = `var(--color-${key})`;
  const dataKey: string = key;
  const shared = { dataKey, name: label, isAnimationActive: false };
  if (shape === "bar") {
    return <Bar key={key} {...shared} stackId="total" fill={color} maxBarSize={24} />;
  }
  if (shape === "area") {
    return (
      <Area
        key={key}
        {...shared}
        type="monotone"
        stroke={color}
        fill={color}
        fillOpacity={0.18}
        strokeWidth={2}
        dot={false}
      />
    );
  }
  return (
    <Line
      key={key}
      {...shared}
      type="monotone"
      stroke={color}
      strokeWidth={shape === "dashed" ? 1.5 : 2}
      strokeDasharray={shape === "dashed" ? "4 3" : undefined}
      dot={isolatedDot(rows, key, color)}
      activeDot={{ r: 3 }}
    />
  );
}

function isolatedDot<Row extends MetricRow>(rows: Row[], key: keyof Row, color: string) {
  return function IsolatedDot({ cx, cy, index }: { cx?: number; cy?: number; index?: number }) {
    const alone =
      index !== undefined &&
      rows[index]?.[key] != null &&
      rows[index - 1]?.[key] == null &&
      rows[index + 1]?.[key] == null;
    if (!alone || cx === undefined || cy === undefined) return <g key={index} />;
    return <circle key={index} cx={cx} cy={cy} r={2.5} fill={color} />;
  };
}
