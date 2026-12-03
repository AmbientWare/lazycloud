import { useEffect, useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Loader2, Play, Square, TriangleAlert } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ContainerFileBrowser } from "@/components/shared/ContainerFileBrowser";
import { ContainerMetricsCharts } from "@/components/shared/ContainerMetricsCharts";
import { CliHint } from "@/components/shared/CliHint";
import { DiskFailure } from "@/components/shared/DiskFailure";
import { PanelErrorBoundary } from "@/components/shared/ErrorBoundary";
import { Fact } from "@/components/shared/Fact";
import { FactGrid } from "@/components/shared/Fact/FactGrid";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { DrawerHeader } from "@/components/shared/DrawerHeader";
import { ShellButton } from "@/components/shared/ShellDialog";
import { LogViewer } from "@/components/shared/TaskDrawer/LogViewer";
import { Button } from "@/components/ui/button";
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import type { Schemas } from "@/lib/api/client";
import { formatBytes } from "@/lib/format";
import { containerMetricsQueryOptions } from "@/lib/queries/containers";
import {
  SETTLED_DEVBOX_PHASES,
  devboxQueryOptions,
  startDevboxMutationOptions,
  stopDevboxMutationOptions,
  workloadRunning,
} from "@/lib/queries/deployments";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { VersionHistory } from "./VersionHistory";
import { WorkloadConfiguration } from "./WorkloadConfiguration";

type Devbox = Schemas["Devbox"];

const PHASE_LABELS: Record<Schemas["DevboxPhase"], string> = {
  stopped: "Stopped",
  queued: "Waiting for a machine",
  pulling_image: "Pulling image",
  restoring_disk: "Restoring disk",
  starting: "Starting",
  running: "Running",
  stopping: "Saving disk",
  failed: "Start failed",
};

function PhaseLabel({ phase }: { phase: Schemas["DevboxPhase"] }) {
  return (
    <span className="flex min-w-0 items-center gap-2">
      {SETTLED_DEVBOX_PHASES.has(phase) ? null : (
        <Loader2 className="size-3.5 shrink-0 animate-spin text-warning" aria-hidden="true" />
      )}
      <span className="truncate">{PHASE_LABELS[phase]}</span>
    </span>
  );
}

type DevboxAction =
  | { kind: "busy"; label: string; reason: string }
  | { kind: "power"; start: boolean; stop: "Stop" | "Cancel" | null };

function devboxAction(
  devbox: Devbox,
  request: { starting: boolean; stopping: boolean },
): DevboxAction {
  if (request.stopping) {
    return { kind: "busy", label: "Stopping…", reason: "Stopping the container" };
  }
  if (devbox.phase === "stopping") {
    return {
      kind: "busy",
      label: "Stopping…",
      reason: "Saving disk. Start is available once it is saved.",
    };
  }
  if (devbox.state === "starting") return { kind: "power", start: false, stop: "Cancel" };
  if (request.starting) {
    return { kind: "busy", label: "Starting…", reason: "Asking for a machine" };
  }
  if (devbox.state === "running") return { kind: "power", start: false, stop: "Stop" };
  return { kind: "power", start: true, stop: devbox.phase === "failed" ? "Stop" : null };
}

const STOP_CONFIRM_TIMEOUT_MS = 2 * 60_000;

function stopSettled(devbox: Devbox, stoppingContainerId: string | undefined): boolean {
  if (devbox.state === "stopped") return true;
  if (devbox.container_id === undefined) return devbox.state === "starting";
  return devbox.container_id !== stoppingContainerId;
}

export function DevboxActions({
  workspace,
  workload,
}: {
  workspace: string;
  workload: Schemas["Workload"];
}) {
  const queryClient = useQueryClient();
  const [stopRequest, setStopRequest] = useState<{ containerId: string | undefined } | null>(null);
  const stopRequested = stopRequest !== null;
  const status = useQuery(
    devboxQueryOptions(workspace, workload, { awaitingChange: stopRequested }),
  );
  const devbox = status.data;
  const key = workspaceQueryKeys.workloads.devbox(workspace, workload);
  const cancelPolls = () => queryClient.cancelQueries({ queryKey: key });
  const start = useMutation({
    ...startDevboxMutationOptions(workspace, workload),
    onMutate: cancelPolls,
    onSuccess: async (next) => {
      queryClient.setQueryData(key, next);
      await queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.workloads.root(workspace),
      });
    },
    onError: () => queryClient.invalidateQueries({ queryKey: key }),
  });
  const stop = useMutation({
    ...stopDevboxMutationOptions(workspace, workload),
    onMutate: cancelPolls,
    onSuccess: (next) => queryClient.setQueryData(key, next),
    onError: () => {
      setStopRequest(null);
      return queryClient.invalidateQueries({ queryKey: key });
    },
  });
  if (stopRequest && !stop.isPending && devbox && stopSettled(devbox, stopRequest.containerId)) {
    setStopRequest(null);
  }
  useEffect(() => {
    if (!stopRequest) return;
    const timeout = window.setTimeout(() => setStopRequest(null), STOP_CONFIRM_TIMEOUT_MS);
    return () => window.clearTimeout(timeout);
  }, [stopRequest]);

  if (status.isPending) {
    return (
      <div className="flex items-center gap-2" aria-hidden="true">
        <Skeleton className="h-8 w-20" />
        <Skeleton className="h-8 w-24" />
      </div>
    );
  }
  if (!devbox) return null;

  const action = devboxAction(devbox, {
    starting: start.isPending,
    stopping: stop.isPending || stopRequested,
  });
  const error = start.error ?? stop.error;

  return (
    <>
      <ActionError error={error} />
      <ShellButton
        containerId={devbox.container_id ?? null}
        running={devbox.state === "running"}
        disabledReason={
          devbox.state === "starting"
            ? "Shell opens once the devbox is running"
            : "Start the devbox to open a shell"
        }
      />
      {action.kind === "busy" ? (
        // A disabled button takes no pointer events, so the wrapper carries its reason.
        <span className="inline-flex" title={action.reason}>
          <Button type="button" variant="outline" size="sm" className="min-w-26" pending>
            {action.label}
            <span className="sr-only">{action.reason}</span>
          </Button>
        </span>
      ) : (
        <>
          {action.start ? (
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="min-w-26"
              icon={<Play />}
              onClick={() => {
                stop.reset();
                start.mutate();
              }}
            >
              Start
            </Button>
          ) : null}
          {action.stop ? (
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="min-w-26"
              title={
                action.stop === "Cancel"
                  ? `Cancel the start: ${PHASE_LABELS[devbox.phase]}`
                  : undefined
              }
              icon={<Square className="fill-current" />}
              onClick={() => {
                start.reset();
                setStopRequest({ containerId: devbox.container_id });
                stop.mutate();
              }}
            >
              {action.stop}
            </Button>
          ) : null}
        </>
      )}
    </>
  );
}

export function DevboxConnect({
  workspace,
  workload,
}: {
  workspace: string;
  workload: Schemas["Workload"];
}) {
  const status = useQuery({
    ...devboxQueryOptions(workspace, workload),
    refetchInterval: false,
  });
  const devbox = status.data;

  if (status.isError) return <PanelError message={status.error.message} />;
  if (!devbox) {
    return (
      <div className="grid gap-3 xl:grid-cols-[minmax(0,5fr)_minmax(0,6fr)]" aria-hidden="true">
        <div className="space-y-2">
          <Skeleton className="h-8 w-full" />
          <Skeleton className="h-8 w-full" />
        </div>
        <Skeleton className="h-12 w-full" />
      </div>
    );
  }

  return (
    <div className="content-transition grid min-w-0 gap-x-8 gap-y-4 xl:grid-cols-[minmax(0,5fr)_minmax(0,6fr)]">
      <div className="min-w-0 space-y-2">
        <ConnectRow label="SSH" value={devbox.ssh_command} copyLabel="SSH command" prompt />
        <ConnectRow label="SSH config host" value={devbox.ssh_host} copyLabel="SSH host" />
      </div>
      <div className="min-w-0 space-y-3">
        <FactGrid columns={4} className="sm:grid-cols-[minmax(0,1.5fr)_repeat(3,minmax(0,1fr))]">
          <Fact
            label="Status"
            title={devbox.phase === "failed" ? undefined : PHASE_LABELS[devbox.phase]}
            value={
              devbox.phase === "failed" ? (
                <FailedStart workspace={workspace} devbox={devbox} />
              ) : (
                <PhaseLabel phase={devbox.phase} />
              )
            }
          />
          <Fact
            label="Connections"
            value={devbox.state === "running" ? `${devbox.open_connections} open` : "None"}
          />
          <Fact label="Idle stop" value={idleStop(devbox)} />
          <Fact
            label="Disk"
            value={devbox.disk ? formatBytes(devbox.disk.size_bytes) : "Created on first start"}
          />
        </FactGrid>
        {devbox.disk?.failure ? <DiskFailure failure={devbox.disk.failure} /> : null}
      </div>
    </div>
  );
}

function FailedStart({ workspace, devbox }: { workspace: string; devbox: Devbox }) {
  const [open, setOpen] = useState(false);
  const containerId = devbox.failed_container_id;
  const label = (
    <>
      <TriangleAlert className="size-3.5 shrink-0" aria-hidden="true" />
      <span className="truncate">{PHASE_LABELS.failed}</span>
    </>
  );
  if (!containerId) {
    return (
      <span
        className="flex min-w-0 items-center gap-2 text-destructive"
        title={devbox.phase_reason}
      >
        {label}
      </span>
    );
  }
  return (
    <>
      <button
        type="button"
        className="flex min-w-0 max-w-full items-center gap-2 rounded-sm text-destructive outline-none hover:underline focus-visible:ring-2 focus-visible:ring-ring"
        aria-haspopup="dialog"
        title={devbox.phase_reason}
        onClick={() => setOpen(true)}
      >
        {label}
      </button>
      <Sheet open={open} onOpenChange={setOpen}>
        <SheetContent
          aria-describedby={undefined}
          className="gap-0 bg-background max-sm:left-0 max-sm:right-0 max-sm:max-w-none max-sm:border-l-0 sm:max-w-3xl xl:max-w-4xl"
        >
          <DrawerHeader className="flex min-h-14 items-center">
            <SheetTitle>Start logs</SheetTitle>
          </DrawerHeader>
          {open ? (
            <PanelErrorBoundary key={containerId} title="Logs could not be displayed">
              <LogViewer
                workspace={workspace}
                source={{ output: containerId }}
                className="min-h-0 flex-1"
              />
            </PanelErrorBoundary>
          ) : null}
        </SheetContent>
      </Sheet>
    </>
  );
}

function ConnectRow({
  label,
  value,
  copyLabel,
  prompt = false,
}: {
  label: string;
  value: string;
  copyLabel: string;
  prompt?: boolean;
}) {
  return (
    <div className="grid min-w-0 grid-cols-[6.5rem_minmax(0,1fr)] items-center gap-3">
      <span className="text-xs text-muted-foreground">{label}</span>
      <CliHint command={value} copyLabel={copyLabel} prompt={prompt} />
    </div>
  );
}

function idleStop(devbox: Devbox): ReactNode {
  if (devbox.idle_deadline) return <LiveRelativeTime value={devbox.idle_deadline} />;
  if (devbox.state === "running" && devbox.open_connections > 0) return "Not while connected";
  return "None";
}

export function DevboxWorkspace({
  workspace,
  workload,
  spec,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  spec: Schemas["WorkloadSpec"];
}) {
  const status = useQuery({
    ...devboxQueryOptions(workspace, workload),
    refetchInterval: false,
  });
  const devbox = status.data;

  return (
    <>
      <Tabs
        key={workload.id}
        defaultValue="files"
        className="panel flex min-h-[32rem] flex-col overflow-hidden rounded-md xl:min-h-0"
      >
        <LinearTabsList ariaLabel="Devbox views" className="min-h-11 shrink-0 bg-card px-2">
          <LinearTab value="files">Files</LinearTab>
          <LinearTab value="versions">Versions</LinearTab>
          <LinearTab value="configuration">Configuration</LinearTab>
        </LinearTabsList>
        <TabsContent value="files" className="m-0 min-h-0 flex-1 overflow-hidden">
          {status.isError ? (
            <PanelError message={status.error.message} />
          ) : !devbox ? (
            <Skeleton className="m-3 h-40" aria-hidden="true" />
          ) : devbox.state === "running" && devbox.container_id ? (
            <PanelErrorBoundary key={devbox.container_id} title="Files could not be displayed">
              <ContainerFileBrowser
                containerId={devbox.container_id}
                rootPath="/"
                writable={false}
                className="h-full"
              />
            </PanelErrorBoundary>
          ) : (
            <PanelEmpty
              message={
                SETTLED_DEVBOX_PHASES.has(devbox.phase) ? (
                  notRunningMessage(devbox)
                ) : (
                  <span className="flex justify-center" role="status">
                    <PhaseLabel phase={devbox.phase} />
                  </span>
                )
              }
              detail={
                workloadRunning(workload) && devbox.phase === "stopped" ? (
                  <>
                    <code className="font-mono">{devbox.ssh_command}</code> starts it.
                  </>
                ) : undefined
              }
              className="h-56"
            />
          )}
        </TabsContent>
        <TabsContent value="versions" className="m-0 min-h-0 flex-1 overflow-auto">
          <VersionHistory workspace={workspace} workload={workload} />
        </TabsContent>
        <TabsContent value="configuration" className="m-0 min-h-0 flex-1 overflow-auto">
          <WorkloadConfiguration spec={spec} />
        </TabsContent>
      </Tabs>

      <Panel
        title="Metrics"
        className="min-h-[24rem] shrink-0 xl:min-h-0"
        contentClassName="p-4"
        action={
          devbox?.container_id ? (
            <MetricsUpdated workspace={workspace} containerId={devbox.container_id} />
          ) : null
        }
      >
        <DevboxMetrics
          workspace={workspace}
          devbox={devbox}
          gpu={(spec.resources.gpu_count ?? 0) > 0}
        />
      </Panel>
    </>
  );
}

function DevboxMetrics({
  workspace,
  devbox,
  gpu,
}: {
  workspace: string;
  devbox: Devbox | undefined;
  gpu: boolean;
}) {
  const containerId = devbox?.container_id;
  const metrics = useQuery({
    ...containerMetricsQueryOptions(workspace, containerId ?? "", devbox?.state === "running"),
    enabled: containerId !== undefined,
  });
  if (metrics.isError) return <PanelError message={metrics.error.message} layout="centered" />;
  return (
    <PanelErrorBoundary title="Metrics could not be displayed">
      <ContainerMetricsCharts
        metrics={containerId ? metrics.data : undefined}
        pending={!devbox || (containerId !== undefined && metrics.isPending)}
        empty={containerId ? undefined : "Metrics appear while the devbox runs"}
        gpu={gpu}
        showIo={false}
        className="lg:grid-cols-1"
      />
    </PanelErrorBoundary>
  );
}

function MetricsUpdated({ workspace, containerId }: { workspace: string; containerId: string }) {
  const metrics = useQuery(containerMetricsQueryOptions(workspace, containerId, false));
  const latest = metrics.data?.points.at(-1)?.timestamp;
  if (!latest) return null;
  return (
    <span className="text-2xs text-muted-foreground">
      Updated <LiveRelativeTime value={latest} />
    </span>
  );
}

function notRunningMessage(devbox: Devbox): string {
  if (devbox.phase === "failed") return devbox.phase_reason ?? "The last start failed";
  return "Files appear while the devbox runs";
}
