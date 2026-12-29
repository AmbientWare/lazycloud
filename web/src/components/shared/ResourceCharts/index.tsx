import { MetricChart } from "@/components/shared/MetricChart";
import { EMPTY_BYTE_TICKS, EMPTY_CPU_TICKS } from "@/components/shared/MetricChart/ticks";
import { formatBytes, formatCpu } from "@/lib/format";

export type ResourceRow = {
  label: string;
  cpuUsed: number;
  cpuReserved: number;
  memoryUsed: number;
  memoryReserved: number;
  gpuMemoryUsed: number | null;
  gpuMemoryTotal: number | null;
};

export function ResourceCharts({
  rows,
  gpu = false,
  gpuType,
  compact,
  empty,
}: {
  rows: ResourceRow[];
  gpu?: boolean;
  gpuType?: string;
  compact: boolean;
  empty?: string;
}) {
  const latest = rows.at(-1);
  const shared = { rows, compact, empty };
  return (
    <>
      <MetricChart
        {...shared}
        title="CPU"
        series={[
          { key: "cpuUsed", label: "Used", shape: "line", tone: "main" },
          { key: "cpuReserved", label: "Reserved", shape: "step", tone: "muted" },
        ]}
        emptyTicks={EMPTY_CPU_TICKS}
        format={formatCpu}
        readout={latest && ofReserved(latest.cpuUsed, latest.cpuReserved, formatCpu)}
      />
      <MetricChart
        {...shared}
        title="Memory"
        series={[
          { key: "memoryUsed", label: "Used", shape: "line", tone: "main" },
          { key: "memoryReserved", label: "Reserved", shape: "step", tone: "muted" },
        ]}
        emptyTicks={EMPTY_BYTE_TICKS}
        format={formatBytes}
        readout={latest && ofReserved(latest.memoryUsed, latest.memoryReserved, formatBytes)}
      />
      {gpu || rows.some((row) => row.gpuMemoryTotal) ? (
        <MetricChart
          {...shared}
          title={gpuType ? `${gpuType} memory` : "GPU memory"}
          series={[
            { key: "gpuMemoryUsed", label: "Used", shape: "line", tone: "main" },
            { key: "gpuMemoryTotal", label: "Total", shape: "step", tone: "muted" },
          ]}
          emptyTicks={EMPTY_BYTE_TICKS}
          format={formatBytes}
          readout={latest && ofReserved(latest.gpuMemoryUsed, latest.gpuMemoryTotal, formatBytes)}
        />
      ) : null}
    </>
  );
}

function ofReserved(
  used: number | null,
  reserved: number | null,
  format: (value: number) => string,
): string | null {
  return used !== null && reserved ? `${format(used)} of ${format(reserved)}` : null;
}
