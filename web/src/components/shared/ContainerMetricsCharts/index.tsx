import { MetricChart } from "@/components/shared/MetricChart";
import { EMPTY_BYTE_TICKS, EMPTY_CPU_TICKS } from "@/components/shared/MetricChart/ticks";
import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatCpu } from "@/lib/format";
import { cn } from "@/lib/utils";

import { buildMetricData, formatBytesPerSecond, latestComputeReadout } from "./metrics";

const EMPTY_RATE_TICKS = [0, 256, 512, 768, 1024].map((kibibytes) => kibibytes * 1024);
const RESERVED_COLOR = "var(--muted-foreground)";

export function ContainerMetricsCharts({
  metrics,
  pending = false,
  empty = "No compute samples",
  gpu = false,
  showIo = true,
  compact = false,
  className,
}: {
  metrics: Schemas["ContainerMetrics"] | undefined;
  pending?: boolean;
  empty?: string;
  gpu?: boolean;
  showIo?: boolean;
  compact?: boolean;
  className?: string;
}) {
  const rows = metrics ? buildMetricData(metrics) : [];
  const hasGpu = gpu || rows.some((point) => point.gpuMemoryTotal > 0);
  const readout = latestComputeReadout(rows);
  const shared = { rows, compact, empty: pending || rows.length > 0 ? undefined : empty };

  return (
    <div
      aria-busy={pending}
      className={cn("grid grid-cols-1 gap-x-6 gap-y-5 lg:grid-cols-2", className)}
    >
      <MetricChart
        {...shared}
        title="CPU"
        series={[
          { key: "cpuUsed", label: "Used", color: "var(--chart-1)", shape: "area" },
          { key: "cpuTotal", label: "Reserved", color: RESERVED_COLOR, shape: "dashed" },
        ]}
        ticks={EMPTY_CPU_TICKS}
        format={formatCpu}
        readout={readout?.cpu}
      />
      <MetricChart
        {...shared}
        title="Memory"
        series={[
          { key: "memoryUsed", label: "Used", color: "var(--chart-2)", shape: "area" },
          { key: "memoryTotal", label: "Reserved", color: RESERVED_COLOR, shape: "dashed" },
        ]}
        ticks={EMPTY_BYTE_TICKS}
        format={formatBytes}
        readout={readout?.memory}
      />
      {hasGpu ? (
        <MetricChart
          {...shared}
          title="GPU memory"
          series={[
            { key: "gpuMemoryUsed", label: "Used", color: "var(--chart-3)", shape: "area" },
            { key: "gpuMemoryTotal", label: "Total", color: RESERVED_COLOR, shape: "dashed" },
          ]}
          ticks={EMPTY_BYTE_TICKS}
          format={formatBytes}
          readout={readout?.gpuMemory}
        />
      ) : null}
      {showIo ? (
        <>
          <MetricChart
            {...shared}
            title="Network"
            series={[
              { key: "networkRecvRate", label: "Received", color: "var(--chart-5)", shape: "line" },
              { key: "networkSentRate", label: "Sent", color: "var(--chart-5)", shape: "dashed" },
            ]}
            ticks={EMPTY_RATE_TICKS}
            format={formatBytesPerSecond}
            readout={readout?.network}
          />
          <MetricChart
            {...shared}
            title="Disk I/O"
            series={[
              { key: "diskReadRate", label: "Read", color: "var(--chart-4)", shape: "line" },
              { key: "diskWriteRate", label: "Written", color: "var(--chart-4)", shape: "dashed" },
            ]}
            ticks={EMPTY_RATE_TICKS}
            format={formatBytesPerSecond}
            readout={readout?.disk}
          />
        </>
      ) : null}
    </div>
  );
}
