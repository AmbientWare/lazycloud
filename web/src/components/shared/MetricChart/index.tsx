import type { ReactNode } from "react";
import { Bar, CartesianGrid, ComposedChart, Line, XAxis, YAxis } from "recharts";

import {
  ChartContainer,
  ChartTooltip,
  ChartTooltipContent,
  ChartTooltipRow,
  axisStyle,
  emptyAxis,
  formatChartValue,
} from "@/components/ui/chart";
import { cn } from "@/lib/utils";

type MetricRow = { label: string };

export type MetricSeries<Row extends MetricRow> = {
  key: Exclude<keyof Row & string, "label">;
  label: string;
  shape: "line" | "step" | "bar";
  tone: "main" | "muted" | "failed";
};

const TONES: Record<MetricSeries<MetricRow>["tone"], { color: string; opacity: number }> = {
  main: { color: "var(--chart-1)", opacity: 0.85 },
  muted: { color: "var(--muted-foreground)", opacity: 0.45 },
  failed: { color: "var(--destructive)", opacity: 0.85 },
};

const NO_CONFIG = {};

export function MetricChart<Row extends MetricRow>({
  title,
  rows,
  series,
  format,
  emptyTicks,
  readout,
  empty,
  compact = false,
}: {
  title: string;
  rows: Row[];
  series: MetricSeries<Row>[];
  format: (value: number) => string;
  emptyTicks: number[];
  readout?: ReactNode;
  empty?: string;
  compact?: boolean;
}) {
  const plotted =
    !empty && rows.some((row) => series.some(({ key }) => typeof row[key] === "number"));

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
        config={NO_CONFIG}
        className={cn("aspect-auto w-full", compact ? "h-24" : "h-44")}
        empty={empty}
      >
        <ComposedChart
          data={rows}
          syncId="metrics"
          syncMethod="value"
          barCategoryGap="30%"
          margin={{ top: 8, right: 8, bottom: 0, left: 0 }}
        >
          <CartesianGrid stroke="var(--border)" strokeOpacity={0.6} vertical={false} />
          <XAxis
            {...axisStyle}
            dataKey="label"
            interval="preserveStartEnd"
            minTickGap={96}
            tickMargin={4}
          />
          <YAxis
            {...axisStyle}
            width={62}
            tickCount={compact ? 2 : 3}
            {...emptyAxis(!plotted, [emptyTicks[0], emptyTicks[emptyTicks.length - 1]])}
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
          {plotted ? series.map((one) => plot(rows, one)) : null}
        </ComposedChart>
      </ChartContainer>
    </section>
  );
}

function plot<Row extends MetricRow>(rows: Row[], { key, label, shape, tone }: MetricSeries<Row>) {
  const { color, opacity } = TONES[tone];
  const dataKey: string = key;
  const shared = { dataKey, name: label, isAnimationActive: false };
  if (shape === "bar") {
    return (
      <Bar
        key={key}
        {...shared}
        stackId="total"
        fill={color}
        fillOpacity={opacity}
        maxBarSize={8}
      />
    );
  }
  return (
    <Line
      key={key}
      {...shared}
      type={shape === "step" ? "stepAfter" : "monotone"}
      stroke={color}
      strokeOpacity={opacity}
      strokeWidth={tone === "main" ? 1.5 : 1}
      dot={isolatedDot(rows, key, color)}
      activeDot={{ r: 2.5, strokeWidth: 0 }}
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
    return <circle key={index} cx={cx} cy={cy} r={2} fill={color} />;
  };
}
