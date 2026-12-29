import { useQuery } from "@tanstack/react-query";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { CliHint } from "@/components/shared/CliHint";
import { ContainerMetricsCharts } from "@/components/shared/ContainerMetricsCharts";
import { CopyId } from "@/components/shared/CopyId";
import { PanelErrorBoundary } from "@/components/shared/ErrorBoundary";
import { Fact } from "@/components/shared/Fact";
import { FactGrid } from "@/components/shared/Fact/FactGrid";
import { LiveDuration, LiveRelativeTime } from "@/components/shared/LiveTime";
import { LogViewer } from "@/components/shared/LogViewer";
import { Panel } from "@/components/shared/Panel";
import { PanelError } from "@/components/shared/PanelError";
import { ShellButton } from "@/components/shared/ShellDialog";
import { StatusChip } from "@/components/shared/StatusChip";
import { StopCause } from "@/components/shared/StopCause";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { shortId } from "@/lib/format";
import { containerMetricsQueryOptions, containerQueryOptions } from "@/lib/queries/containers";
import { workloadQueryOptions } from "@/lib/queries/deployments";
import type { MetricRange } from "@/lib/queries/metric-range";
import type { WorkloadRef } from "@/lib/queries/workspace-keys";

import { AllActivityLink } from "./AllActivityLink";
import { ContainerPicker } from "./ContainerPicker";
import { MetricRangeControl } from "./MetricRangeControl";
import { containerPlacement } from "./pod-instance-format";

/** One container of the workload: where it runs, what it used and what it wrote. */
export function ContainerPane({
  workspace,
  workload,
  containerId,
  range,
}: {
  workspace: string;
  workload: WorkloadRef;
  containerId: string;
  range: MetricRange;
}) {
  const container = useQuery(containerQueryOptions(workspace, containerId));
  if (container.data) {
    const { app, name } = container.data;
    if (app === workload.app && name === workload.name) {
      return (
        <>
          <ContainerSummary workspace={workspace} workload={workload} container={container.data} />
          <ContainerMetrics
            workspace={workspace}
            workload={workload}
            container={container.data}
            range={range}
          />
          <section
            className="panel flex min-h-80 flex-1 flex-col overflow-hidden rounded-md"
            aria-label="Logs"
          >
            <PanelErrorBoundary key={containerId} title="Logs could not be displayed">
              <LogViewer
                workspace={workspace}
                source={
                  workload.kind === "function"
                    ? { container: containerId }
                    : { output: containerId }
                }
                className="min-h-0 flex-1"
              />
            </PanelErrorBoundary>
          </section>
        </>
      );
    }
  }
  return (
    <Panel
      title="Container"
      pending={container.isPending}
      action={<AllActivityLink workspace={workspace} workload={workload} />}
      className="min-h-80 flex-1"
      contentClassName="p-4"
    >
      {container.isPending ? (
        <Skeleton className="h-40 w-full" aria-hidden="true" />
      ) : (
        <ApiErrorNotice
          error={container.error ?? new Error("This container belongs to another workload")}
          title="Container could not be loaded"
          onRetry={() => void container.refetch()}
          retrying={container.isFetching}
        />
      )}
    </Panel>
  );
}

function ContainerSummary({
  workspace,
  workload,
  container,
}: {
  workspace: string;
  workload: WorkloadRef;
  container: Schemas["Container"];
}) {
  const running = container.state === "ready";
  return (
    <Panel
      className="shrink-0"
      title={
        <span className="flex min-w-0 items-center gap-2.5">
          <span className="truncate">Container {shortId(container.id)}</span>
          <StatusChip status={container.state} live={running} />
        </span>
      }
      action={
        <div className="flex shrink-0 items-center gap-2">
          <ShellButton containerId={container.id} running={running} />
          <AllActivityLink workspace={workspace} workload={workload} />
        </div>
      }
      contentClassName="space-y-3 p-3"
    >
      <FactGrid columns={4} className="gap-x-5">
        <Fact label="Placement" value={containerPlacement(container)} />
        <Fact
          label="Uptime"
          value={
            <LiveDuration
              startedAt={container.ready_at}
              finishedAt={container.stopped_at}
              fallback="Not started"
            />
          }
          mono
        />
        <Fact label="Created" value={<LiveRelativeTime value={container.created_at} />} />
        <Fact
          label="Version"
          value={container.version ? `v${container.version}` : "Not deployed"}
          mono
        />
        <Fact label="Image" value={container.image || "None"} mono />
        <Fact label="ID" value={<CopyId value={container.id} className="-ml-1.5" />} />
      </FactGrid>
      <StopCause
        reason={container.stop_reason}
        message={container.exit_message}
        exitCode={container.exit_code}
      />
      {running ? <CliHint command={`lazycloud shell --container-id ${container.id}`} /> : null}
    </Panel>
  );
}

function ContainerMetrics({
  workspace,
  workload,
  container,
  range,
}: {
  workspace: string;
  workload: WorkloadRef;
  container: Schemas["Container"];
  range: MetricRange;
}) {
  const deployed = useQuery(workloadQueryOptions(workspace, workload));
  const metrics = useQuery(
    containerMetricsQueryOptions(workspace, container.id, container.state === "ready", range),
  );
  return (
    <Panel
      title="Metrics"
      className="shrink-0"
      contentClassName="p-3"
      action={
        <div className="flex flex-wrap items-center justify-end gap-2">
          {deployed.data ? (
            <ContainerPicker
              workspace={workspace}
              workload={deployed.data.workload}
              selected={container.id}
            />
          ) : null}
          <MetricRangeControl value={range} />
        </div>
      }
    >
      {metrics.isError ? (
        <PanelError message={metrics.error.message} layout="centered" />
      ) : (
        <PanelErrorBoundary title="Metrics could not be displayed">
          <ContainerMetricsCharts
            metrics={metrics.data}
            pending={metrics.isPending}
            gpu={(container.gpu_count ?? 0) > 0}
            compact
            className="sm:grid-cols-2 lg:grid-cols-2"
          />
        </PanelErrorBoundary>
      )}
    </Panel>
  );
}
