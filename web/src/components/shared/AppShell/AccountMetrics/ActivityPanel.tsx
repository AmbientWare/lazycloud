import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { format, parseISO } from "date-fns";
import { Bar, BarChart, CartesianGrid, ReferenceLine, XAxis, YAxis } from "recharts";
import type { BarShapeProps } from "recharts";

import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { ShareBar } from "@/components/shared/ShareBar";
import {
  ChartContainer,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "@/components/ui/chart";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { exactTime, shareLabel } from "@/lib/format";
import {
  accountActivityQueryOptions,
  accountActivityRanges,
  type AccountActivityRange,
} from "@/lib/queries/account-metrics";

import {
  ACTIVITY_SERIES_LIMIT,
  activitySeriesColor,
  activitySeriesKey,
  activitySeriesLabels,
  splitGeneratedName,
} from "./series";
import {
  MEASURE_GROUPS,
  emptyWindowMessage,
  flatWindowNote,
  formatReading,
  formatTick,
  measureLabels,
  unitAxisLabels,
  windowSummary,
} from "./units";

type AccountActivity = Schemas["AccountActivity"];
type AccountActivityMeasure = Schemas["ActivityMeasure"];
type AccountActivitySeries = Schemas["AccountActivitySeries"];
type AccountActivityUnit = Schemas["ActivityUnit"];

const RANGES = Object.keys(accountActivityRanges) as AccountActivityRange[];

const PLOT_HEIGHT = "h-44 sm:h-56";

export function ActivityPanel() {
  const [measure, setMeasure] = useState<AccountActivityMeasure>("containers");
  const [range, setRange] = useState<AccountActivityRange>("6h");
  const activity = useQuery(
    accountActivityQueryOptions({ measure, range, limit: ACTIVITY_SERIES_LIMIT }),
  );

  return (
    <section
      aria-label="Account activity"
      className="panel flex min-h-0 flex-1 flex-col overflow-hidden rounded-md"
    >
      <div className="flex shrink-0 flex-wrap items-center gap-2 border-b border-border/80 px-3 py-2">
        <span className="micro-label">Resource</span>
        <Select
          value={measure}
          onValueChange={(next) => setMeasure(next as AccountActivityMeasure)}
        >
          <SelectTrigger size="sm" className="h-7 text-xs" aria-label="Resource">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {MEASURE_GROUPS.map((group) => (
              <SelectGroup key={group.label}>
                <SelectLabel className="micro-label px-2 py-1">{group.label}</SelectLabel>
                {group.measures.map((option) => (
                  <SelectItem key={option} value={option} className="text-xs">
                    {measureLabels[option]}
                  </SelectItem>
                ))}
              </SelectGroup>
            ))}
          </SelectContent>
        </Select>
        <Select value={range} onValueChange={(next) => setRange(next as AccountActivityRange)}>
          <SelectTrigger size="sm" className="h-7 text-xs" aria-label="Time range">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {RANGES.map((option) => (
              <SelectItem key={option} value={option} className="text-xs">
                {accountActivityRanges[option].label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <WindowSummary activity={activity.data} />
      </div>

      <ContentTransition pending={activity.isPending} className="min-h-0 flex-1 overflow-y-auto">
        {activity.isPending ? (
          <ActivitySkeleton />
        ) : activity.isError ? (
          <div className="flex h-full min-h-40 items-center justify-center">
            <PanelError message={activity.error.message} />
          </div>
        ) : (
          <ActivityReading activity={activity.data} measure={measure} range={range} />
        )}
      </ContentTransition>
    </section>
  );
}

function WindowSummary({ activity }: { activity: AccountActivity | undefined }) {
  if (!activity) return <p className="ml-auto" />;
  const { reading, caption } = windowSummary(activity.total, activity.unit);
  return (
    <p className="ml-auto text-2xs text-muted-foreground">
      <span className="font-mono tabular-nums text-foreground">{reading}</span> {caption}
    </p>
  );
}

function ActivityReading({
  activity,
  measure,
  range,
}: {
  activity: AccountActivity;
  measure: AccountActivityMeasure;
  range: AccountActivityRange;
}) {
  const labels = useMemo(() => activitySeriesLabels(activity.series), [activity.series]);

  if (activity.series.length === 0) {
    return (
      <PanelEmpty
        message={emptyWindowMessage(measure, accountActivityRanges[range].label)}
        className="h-full min-h-40 py-8"
      />
    );
  }

  return (
    <>
      <ActivityChart activity={activity} measure={measure} labels={labels} />
      <ActivityBreakdown activity={activity} labels={labels} />
    </>
  );
}

type ChartRow = Record<string, string | number>;

function ActivityChart({
  activity,
  measure,
  labels,
}: {
  activity: AccountActivity;
  measure: AccountActivityMeasure;
  labels: string[];
}) {
  const series = activity.series;
  const windowSeconds = activity.window_seconds;
  const keys = useMemo(() => series.map((_entry, index) => activitySeriesKey(index)), [series]);
  const config = useMemo<ChartConfig>(
    () =>
      Object.fromEntries(
        series.map((entry, index) => [
          activitySeriesKey(index),
          { label: labels[index], color: activitySeriesColor(entry, index) },
        ]),
      ),
    [series, labels],
  );
  const rows = useMemo<ChartRow[]>(() => {
    const spine = series[0]?.buckets ?? [];
    return spine.map((bucket, bucketIndex) => {
      const row: ChartRow = {
        label: formatBucket(bucket.timestamp, windowSeconds),
        full: exactTime(bucket.timestamp),
      };
      for (const [index, entry] of series.entries()) {
        row[activitySeriesKey(index)] = entry.buckets[bucketIndex]?.value ?? 0;
      }
      return row;
    });
  }, [series, windowSeconds]);
  const peak = useMemo(
    () =>
      Math.max(
        0,
        ...rows.map((row) => keys.reduce((stacked, key) => stacked + Number(row[key] ?? 0), 0)),
      ),
    [rows, keys],
  );
  /* One shape per band, held across renders: recharts compares this prop by
     identity, and a fresh closure on every render redraws every column of every
     band whenever anything above this changes. */
  const shapes = useMemo(() => keys.map((key) => activitySegment(key, keys)), [keys]);

  return (
    <div className="px-3 pb-2 pt-3">
      <p className="pl-1 text-2xs font-medium text-muted-foreground">
        {unitAxisLabels[activity.unit]}
      </p>
      <div className="relative">
        <ChartContainer config={config} className={`aspect-auto w-full ${PLOT_HEIGHT}`}>
          <BarChart
            data={rows}
            margin={{ top: 6, right: 6, bottom: 0, left: 0 }}
            barCategoryGap="18%"
          >
            <CartesianGrid stroke="var(--border)" vertical={false} />
            <XAxis
              dataKey="label"
              stroke="var(--muted-foreground)"
              tickLine={false}
              axisLine={false}
              minTickGap={28}
              tickMargin={6}
              tick={{ fontSize: 11 }}
            />
            <YAxis
              stroke="var(--muted-foreground)"
              tickLine={false}
              axisLine={false}
              width={46}
              allowDecimals={activity.unit !== "starts"}
              tickFormatter={(value: number | string) =>
                formatTick(Number(value) || 0, activity.unit)
              }
              tick={{ fontSize: 11 }}
            />
            <ChartTooltip
              cursor={{ fill: "var(--accent)", opacity: 0.5 }}
              content={
                <ChartTooltipContent
                  indicator="dot"
                  labelFormatter={(_value, payload) => bucketTooltipLabel(payload)}
                  formatter={(value, name, item) => (
                    <TooltipReading
                      name={String(name)}
                      color={item.color ?? "var(--muted-foreground)"}
                      value={Number(value) || 0}
                      unit={activity.unit}
                    />
                  )}
                />
              }
            />
            {peak > 0 ? null : (
              <ReferenceLine y={1} ifOverflow="extendDomain" stroke="transparent" />
            )}
            {series.map((_entry, index) => (
              <Bar
                key={keys[index]}
                stackId="activity"
                dataKey={keys[index]}
                name={labels[index]}
                fill={`var(--color-${keys[index]})`}
                maxBarSize={20}
                shape={shapes[index]}
                isAnimationActive={false}
              />
            ))}
          </BarChart>
        </ChartContainer>
        {peak > 0 ? null : (
          <p className="pointer-events-none absolute inset-0 flex items-center justify-center pl-10 text-2xs text-muted-foreground">
            {flatWindowNote(measure)}
          </p>
        )}
      </div>
    </div>
  );
}

const STACK_GAP = 2;
function activitySegment(seriesKey: string, keys: readonly string[]) {
  return ({ x, y, width, height, fill, payload }: BarShapeProps) => {
    if (!(height > 0) || !(width > 0)) return null;
    const row = (payload ?? {}) as ChartRow;
    const topmost = keys.filter((key) => Number(row[key] ?? 0) > 0).at(-1);
    const gap = topmost === seriesKey || height <= STACK_GAP + 1 ? 0 : STACK_GAP;
    const top = y + gap;
    const drawn = height - gap;
    return <rect x={x} y={top} width={width} height={drawn} fill={fill} />;
  };
}

function TooltipReading({
  name,
  color,
  value,
  unit,
}: {
  name: string;
  color: string;
  value: number;
  unit: AccountActivityUnit;
}) {
  return (
    <>
      <span
        className="size-2.5 shrink-0 rounded-xs"
        style={{ background: color }}
        aria-hidden="true"
      />
      <div className="flex flex-1 items-center justify-between gap-6 leading-none">
        <SeriesLabel label={name} className="min-w-0 truncate text-muted-foreground" />
        <span className="font-mono shrink-0 font-medium tabular-nums text-foreground">
          {formatReading(value, unit)}
        </span>
      </div>
    </>
  );
}

function SeriesLabel({ label, className }: { label: string; className?: string }) {
  const { name, identifier } = splitGeneratedName(label);
  return (
    <span className={className} title={label}>
      {name}
      {identifier ? <span className="font-mono">{identifier}</span> : null}
    </span>
  );
}

function ActivityBreakdown({ activity, labels }: { activity: AccountActivity; labels: string[] }) {
  return (
    <div className="border-t border-border/80">
      <p className="micro-label px-3 pb-1 pt-2">By app</p>
      <div role="list" aria-label="Activity by app">
        {activity.series.map((series, index) => (
          <BreakdownRow
            key={activitySeriesKey(index)}
            series={series}
            label={labels[index] ?? ""}
            index={index}
            total={activity.total}
            unit={activity.unit}
          />
        ))}
      </div>
      {activity.series.some((series) => series.kind === "other") ? (
        <p className="px-3 py-2.5 text-2xs leading-5 text-muted-foreground">
          Other apps combines apps with less activity.
        </p>
      ) : null}
    </div>
  );
}

function BreakdownRow({
  series,
  label,
  index,
  total,
  unit,
}: {
  series: AccountActivitySeries;
  label: string;
  index: number;
  total: number;
  unit: AccountActivityUnit;
}) {
  const share = total > 0 ? series.total / total : 0;
  const color = activitySeriesColor(series, index);
  return (
    <div role="listitem" className="flex items-center gap-3 border-t border-border/60 px-3 py-2">
      <span
        className="size-2 shrink-0 rounded-xs"
        style={{ background: color }}
        aria-hidden="true"
      />
      <SeriesLabel label={label} className="min-w-0 flex-1 truncate text-sm text-foreground" />
      <ShareBar share={share} color={color} className="hidden w-32 shrink-0 sm:block" />
      <span className="font-mono w-24 shrink-0 text-right text-sm tabular-nums text-foreground">
        {formatReading(series.total, unit)}
      </span>
      <span className="font-mono w-10 shrink-0 text-right text-2xs tabular-nums text-muted-foreground">
        {shareLabel(share)}
      </span>
    </div>
  );
}

function ActivitySkeleton() {
  return (
    <div aria-hidden="true">
      <div className="px-3 pb-2 pt-3">
        <Skeleton className="h-2.5 w-10" />
        <Skeleton className={`mt-1.5 w-full ${PLOT_HEIGHT}`} />
      </div>
      <div className="border-t border-border/80">
        <div className="px-3 pb-1 pt-2">
          <Skeleton className="h-2.5 w-12" />
        </div>
        {[0, 1, 2, 3].map((slot) => (
          <div key={slot} className="flex items-center gap-3 border-t border-border/60 px-3 py-2">
            <Skeleton className="size-2 shrink-0 rounded-xs" />
            <Skeleton className="h-3.5 flex-1" />
            <Skeleton className="hidden h-1.5 w-32 shrink-0 sm:block" />
            <Skeleton className="h-3.5 w-24 shrink-0" />
          </div>
        ))}
      </div>
    </div>
  );
}

function formatBucket(timestamp: string, windowSeconds: number): string {
  try {
    return format(parseISO(timestamp), windowSeconds > 3600 ? "EEE HH:mm" : "HH:mm");
  } catch {
    return timestamp;
  }
}

function bucketTooltipLabel(payload: readonly { payload?: unknown }[] | undefined): string {
  const row = payload?.[0]?.payload;
  if (row && typeof row === "object" && "full" in row && typeof row.full === "string") {
    return row.full;
  }
  return "";
}
