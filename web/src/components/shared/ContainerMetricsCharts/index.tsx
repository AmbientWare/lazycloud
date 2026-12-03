import { Area, CartesianGrid, ComposedChart, Line, LineChart, XAxis, YAxis } from "recharts";
import type { TooltipValueType } from "recharts";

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
import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatCpu } from "@/lib/format";
import { cn } from "@/lib/utils";

import {
  buildMetricData,
  formatBytesPerSecond,
  latestComputeReadout,
  type MetricDatum,
} from "./metrics";

const METRICS_SYNC_ID = "container-metrics";

type RateKey = keyof Pick<
  MetricDatum,
  "networkRecvRate" | "networkSentRate" | "diskReadRate" | "diskWriteRate"
>;
type LevelKey = keyof Pick<
  MetricDatum,
  "cpuUsed" | "cpuTotal" | "memoryUsed" | "memoryTotal" | "gpuMemoryUsed" | "gpuMemoryTotal"
>;

export function ContainerMetricsCharts({
  metrics,
  pending = false,
  empty = "No compute samples",
  gpu = false,
  showIo = true,
  className,
}: {
  metrics: Schemas["ContainerMetrics"] | undefined;
  pending?: boolean;
  empty?: string;
  gpu?: boolean;
  showIo?: boolean;
  className?: string;
}) {
  const data = metrics ? buildMetricData(metrics) : [];
  const emptyLabel = pending || data.length > 0 ? undefined : empty;
  const hasGpu = gpu || data.some((point) => point.gpuMemoryTotal > 0);
  const readout = latestComputeReadout(data);
  const latest = data.at(-1);
  const gpuReadout = latest?.gpuMemoryTotal ? formatBytes(latest.gpuMemoryUsed) : undefined;
  const diskReadout =
    latest && latest.diskReadRate !== null && latest.diskWriteRate !== null
      ? `Read ${formatBytesPerSecond(latest.diskReadRate)} · write ${formatBytesPerSecond(latest.diskWriteRate)}`
      : undefined;

  return (
    <div
      aria-busy={pending}
      className={cn("grid grid-cols-1 gap-x-6 gap-y-5 lg:grid-cols-2", className)}
    >
      <LevelChart
        title="CPU"
        data={data}
        usedKey="cpuUsed"
        totalKey="cpuTotal"
        usedLabel="Used"
        totalLabel="Reserved"
        color="var(--chart-1)"
        ticks={EMPTY_CPU_TICKS}
        format={formatCpu}
        readout={readout?.cpu}
        empty={emptyLabel}
      />
      <LevelChart
        title="Memory"
        data={data}
        usedKey="memoryUsed"
        totalKey="memoryTotal"
        usedLabel="RSS"
        totalLabel="Total"
        color="var(--chart-2)"
        ticks={EMPTY_BYTE_TICKS}
        format={formatBytes}
        readout={readout?.memory}
        empty={emptyLabel}
      />
      {hasGpu ? (
        <LevelChart
          title="GPU memory"
          data={data}
          usedKey="gpuMemoryUsed"
          totalKey="gpuMemoryTotal"
          usedLabel="Used"
          totalLabel="Total"
          color="var(--chart-3)"
          ticks={EMPTY_BYTE_TICKS}
          format={formatBytes}
          readout={gpuReadout}
          empty={emptyLabel}
        />
      ) : null}
      {showIo ? (
        <>
          <RatePairChart
            title="Network"
            data={data}
            primaryKey="networkRecvRate"
            secondaryKey="networkSentRate"
            primaryLabel="Received"
            secondaryLabel="Sent"
            color="var(--chart-5)"
            readout={readout?.network ?? undefined}
            empty={emptyLabel}
          />
          <RatePairChart
            title="Disk I/O"
            data={data}
            primaryKey="diskReadRate"
            secondaryKey="diskWriteRate"
            primaryLabel="Read"
            secondaryLabel="Written"
            color="var(--chart-4)"
            readout={diskReadout}
            empty={emptyLabel}
          />
        </>
      ) : null}
    </div>
  );
}

const EMPTY_CPU_TICKS = [0, 250, 500, 750, 1000];
const EMPTY_BYTE_TICKS = [0, 256, 512, 768, 1024].map((mebibytes) => mebibytes * 1024 ** 2);
const EMPTY_RATE_TICKS = [0, 256, 512, 768, 1024].map((kibibytes) => kibibytes * 1024);

function ChartHeader({ title, readout }: { title: string; readout?: string }) {
  return (
    <div className="flex items-baseline justify-between gap-2">
      <div className="text-xs font-medium text-muted-foreground">{title}</div>
      {readout ? (
        <div className="font-mono text-xs tabular-nums text-foreground">{readout}</div>
      ) : null}
    </div>
  );
}

function LevelChart({
  title,
  data,
  usedKey,
  totalKey,
  usedLabel,
  totalLabel,
  color,
  ticks,
  format,
  readout,
  empty,
}: {
  title: string;
  data: MetricDatum[];
  usedKey: LevelKey;
  totalKey: LevelKey;
  usedLabel: string;
  totalLabel: string;
  color: string;
  ticks: number[];
  format: (value: number) => string;
  readout?: string;
  empty?: string;
}) {
  const config: ChartConfig = {
    [usedKey]: { label: usedLabel, color },
    [totalKey]: { label: totalLabel, color: "var(--muted-foreground)" },
  };

  return (
    <section className="space-y-2" aria-label={title}>
      <ChartHeader title={title} readout={readout} />
      <ChartContainer config={config} className="h-44 w-full" empty={empty}>
        <ComposedChart
          data={data}
          syncId={METRICS_SYNC_ID}
          margin={{ top: 8, right: 8, bottom: 4, left: 0 }}
        >
          <CartesianGrid stroke="var(--border)" vertical={false} />
          <XAxis {...axisStyle} dataKey="label" minTickGap={28} tickMargin={8} />
          <YAxis
            {...axisStyle}
            width={76}
            {...emptyAxis(data.length === 0, ticks)}
            tickFormatter={(value: number | string) => formatChartValue(value, format)}
          />
          <ChartTooltip content={<ChartTooltipContent formatter={tooltipFormatter(format)} />} />
          <Area
            type="monotone"
            dataKey={usedKey}
            name={usedLabel}
            stroke={`var(--color-${usedKey})`}
            fill={`var(--color-${usedKey})`}
            fillOpacity={0.18}
            strokeWidth={2}
            dot={false}
            isAnimationActive={false}
          />
          <Line
            type="monotone"
            dataKey={totalKey}
            name={totalLabel}
            stroke={`var(--color-${totalKey})`}
            strokeWidth={1.5}
            dot={false}
            strokeDasharray="4 3"
            isAnimationActive={false}
          />
          <ChartLegend content={<ChartLegendContent />} />
        </ComposedChart>
      </ChartContainer>
    </section>
  );
}

function RatePairChart({
  title,
  data,
  primaryKey,
  secondaryKey,
  primaryLabel,
  secondaryLabel,
  color,
  readout,
  empty,
}: {
  title: string;
  data: MetricDatum[];
  primaryKey: RateKey;
  secondaryKey: RateKey;
  primaryLabel: string;
  secondaryLabel: string;
  color: string;
  readout?: string;
  empty?: string;
}) {
  const config: ChartConfig = {
    [primaryKey]: { label: primaryLabel, color },
    [secondaryKey]: { label: secondaryLabel, color },
  };

  return (
    <section className="space-y-2" aria-label={title}>
      <ChartHeader title={title} readout={readout} />
      <ChartContainer config={config} className="h-44 w-full" empty={empty}>
        <LineChart
          data={data}
          syncId={METRICS_SYNC_ID}
          margin={{ top: 8, right: 8, bottom: 4, left: 0 }}
        >
          <CartesianGrid stroke="var(--border)" vertical={false} />
          <XAxis {...axisStyle} dataKey="label" minTickGap={28} tickMargin={8} />
          <YAxis
            {...axisStyle}
            width={76}
            {...emptyAxis(data.length === 0, EMPTY_RATE_TICKS)}
            tickFormatter={(value: number | string) =>
              formatChartValue(value, formatBytesPerSecond)
            }
          />
          <ChartTooltip
            content={<ChartTooltipContent formatter={tooltipFormatter(formatBytesPerSecond)} />}
          />
          <Line
            type="monotone"
            dataKey={primaryKey}
            name={primaryLabel}
            stroke={`var(--color-${primaryKey})`}
            strokeWidth={2}
            dot={false}
            isAnimationActive={false}
          />
          <Line
            type="monotone"
            dataKey={secondaryKey}
            name={secondaryLabel}
            stroke={`var(--color-${secondaryKey})`}
            strokeWidth={2}
            strokeDasharray="5 3"
            dot={false}
            isAnimationActive={false}
          />
          <ChartLegend content={<ChartLegendContent />} />
        </LineChart>
      </ChartContainer>
    </section>
  );
}

function tooltipFormatter(format: (value: number) => string) {
  return (value: TooltipValueType | undefined, name: number | string | undefined) => (
    <ChartTooltipRow name={name} value={formatChartValue(value, format)} />
  );
}
