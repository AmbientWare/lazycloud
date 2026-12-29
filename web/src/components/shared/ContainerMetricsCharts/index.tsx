import type { UseQueryResult } from "@tanstack/react-query";

import { PanelErrorBoundary } from "@/components/shared/ErrorBoundary";
import { MetricChart } from "@/components/shared/MetricChart";
import { PanelError } from "@/components/shared/PanelError";
import { ResourceCharts } from "@/components/shared/ResourceCharts";
import type { Schemas } from "@/lib/api/client";
import { cn } from "@/lib/utils";

import { buildMetricData, formatBytesPerSecond, latestRates } from "./metrics";

const EMPTY_RATE_TICKS = [0, 1024 ** 2];

type Props = {
  query: UseQueryResult<Schemas["ContainerMetrics"]>;
  empty?: string;
  gpu?: boolean;
  showIo?: boolean;
  compact?: boolean;
};

export function ContainerMetricsCharts(props: Props) {
  const { data, error } = props.query;
  if (error && !data) return <PanelError message={error.message} layout="centered" />;
  return (
    <PanelErrorBoundary title="Metrics could not be displayed">
      <Charts {...props} />
    </PanelErrorBoundary>
  );
}

function Charts({
  query,
  empty = "No compute samples",
  gpu,
  showIo = true,
  compact = false,
}: Props) {
  const rows = query.data ? buildMetricData(query.data) : [];
  const rates = latestRates(rows);
  const shared = { rows, compact, empty: query.isLoading || rows.length > 0 ? undefined : empty };

  return (
    <div
      aria-busy={query.isLoading}
      className={cn("grid grid-cols-1 gap-x-6 gap-y-5", compact && "sm:grid-cols-2")}
    >
      <ResourceCharts
        {...shared}
        gpu={gpu}
        gpuType={query.data?.points.find((point) => point.gpu_type)?.gpu_type}
      />
      {showIo ? (
        <>
          <MetricChart
            {...shared}
            title="Network"
            series={[
              { key: "networkRecvRate", label: "Received", shape: "line", tone: "main" },
              { key: "networkSentRate", label: "Sent", shape: "line", tone: "muted" },
            ]}
            emptyTicks={EMPTY_RATE_TICKS}
            format={formatBytesPerSecond}
            readout={rates?.network}
          />
          <MetricChart
            {...shared}
            title="Disk"
            series={[
              { key: "diskReadRate", label: "Read", shape: "line", tone: "main" },
              { key: "diskWriteRate", label: "Written", shape: "line", tone: "muted" },
            ]}
            emptyTicks={EMPTY_RATE_TICKS}
            format={formatBytesPerSecond}
            readout={rates?.disk}
          />
        </>
      ) : null}
    </div>
  );
}
