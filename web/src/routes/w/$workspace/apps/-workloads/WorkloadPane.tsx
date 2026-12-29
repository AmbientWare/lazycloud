import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";

import { PanelErrorBoundary } from "@/components/shared/ErrorBoundary";
import { LogViewer } from "@/components/shared/LogViewer";
import { Panel } from "@/components/shared/Panel";
import type { Schemas } from "@/lib/api/client";
import { shortId } from "@/lib/format";
import { formatCostNanos } from "@/lib/money";
import type { MetricRange } from "@/lib/queries/metric-range";
import { workloadCostQueryOptions } from "@/lib/queries/usage";

import { ContainerPicker } from "./ContainerPicker";
import { MetricRangeControl } from "./MetricRangeControl";
import { WorkloadCharts } from "./WorkloadCharts";

/** Everything the workload's containers do together. */
export function WorkloadPane({
  workspace,
  workload,
  range,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  range: MetricRange;
}) {
  const { app, kind, name } = workload;
  return (
    <>
      <Panel
        title="Metrics"
        className="shrink-0"
        contentClassName="p-3"
        action={
          <div className="flex flex-wrap items-center justify-end gap-2">
            <WorkloadCost workloadId={workload.id} range={range} />
            <ContainerPicker workspace={workspace} workload={workload} />
            <MetricRangeControl value={range} />
          </div>
        }
      >
        <PanelErrorBoundary title="Metrics could not be displayed">
          <WorkloadCharts workspace={workspace} workload={workload} range={range} />
        </PanelErrorBoundary>
      </Panel>
      <section
        className="panel flex min-h-80 flex-1 flex-col overflow-hidden rounded-md"
        aria-label="Logs"
      >
        <PanelErrorBoundary title="Logs could not be displayed">
          <LogViewer
            workspace={workspace}
            source={{ workload: { app, kind, name } }}
            container={(containerId) => (
              <Link
                to="/w/$workspace/apps/$app/workloads/$kind/$name/instances/$containerId"
                params={{ workspace, app, kind, name, containerId }}
                search={true}
                title={`Show only container ${containerId}`}
                className="interactive-link truncate text-muted-foreground"
              >
                {shortId(containerId)}
              </Link>
            )}
            className="min-h-0 flex-1"
          />
        </PanelErrorBoundary>
      </section>
    </>
  );
}

function WorkloadCost({ workloadId, range }: { workloadId: string; range: MetricRange }) {
  const cost = useQuery(workloadCostQueryOptions(workloadId, range));
  if (!cost.data?.cost_nanos) return null;
  return (
    <span className="text-xs text-muted-foreground max-sm:hidden">
      Cost{" "}
      <span className="font-mono tabular-nums text-foreground">
        {formatCostNanos(cost.data.cost_nanos, cost.data.currency)}
      </span>
    </span>
  );
}
