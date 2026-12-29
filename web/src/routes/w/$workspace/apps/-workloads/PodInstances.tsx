import { useMemo, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Check, ChevronRight, Minus, Plus, Server } from "lucide-react";
import { toast } from "sonner";

import {
  InfiniteScrollBoundary,
  type NextPageQuery,
} from "@/components/shared/InfiniteScrollBoundary";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { TitledRowsSkeleton } from "@/components/shared/RowsSkeleton";
import { PanelError } from "@/components/shared/PanelError";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { StatusChip } from "@/components/shared/StatusChip";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import type { Schemas } from "@/lib/api/client";
import { countLabel, shortId } from "@/lib/format";
import { useLiveNow } from "@/hooks/use-live-now";
import { scaleWorkloadMutationOptions, workloadRunning } from "@/lib/queries/deployments";
import { invalidateWorkloadState } from "@/lib/queries/apps";

import { podInstanceUptime } from "./pod-instance-format";

export type PodInstanceStatusFilter = "active" | "all";

export function PodInstances({
  workspace,
  workload,
  statusFilter,
  onStatusFilterChange,
  containers,
  loading,
  error,
  nextCursor,
  query,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  statusFilter: PodInstanceStatusFilter;
  onStatusFilterChange: (filter: PodInstanceStatusFilter) => void;
  containers: Schemas["Container"][];
  loading: boolean;
  error: Error | null;
  nextCursor: string | undefined;
  query: NextPageQuery;
}) {
  const instances = useMemo(() => orderInstances(containers), [containers]);
  const active = instances.filter((container) => container.state !== "stopped").length;
  const running = instances.filter((container) => container.state === "ready").length;
  const now = useLiveNow(running > 0);

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex min-h-11 shrink-0 flex-wrap items-center justify-between gap-x-3 gap-y-2 border-b border-border/80 px-3 py-2">
        <p className="text-2xs text-muted-foreground">
          {countLabel(active, "active", "active")} · {configuredContainersLabel(workload)}{" "}
          configured
        </p>
        <InstanceControls
          workspace={workspace}
          workload={workload}
          running={running}
          statusFilter={statusFilter}
          onStatusFilterChange={onStatusFilterChange}
        />
      </div>
      <div className="flex min-h-0 flex-1 flex-col bg-muted/10">
        <InstanceListHeader />
        <ContentTransition
          pending={loading}
          className="min-h-0 flex-1 overflow-y-auto"
          role="list"
          aria-label="Pod containers"
        >
          {loading ? (
            <TitledRowsSkeleton />
          ) : error ? (
            <PanelError message={error.message} />
          ) : instances.length ? (
            <>
              {instances.map((container) => (
                <InstanceRow
                  key={container.id}
                  workspace={workspace}
                  container={container}
                  now={now}
                />
              ))}
              <InfiniteScrollBoundary
                nextCursor={nextCursor}
                query={query}
                resourceLabel="containers"
              />
            </>
          ) : (
            <PanelEmpty
              icon={Server}
              message={statusFilter === "active" ? "No active containers" : "No containers"}
              detail={statusFilter === "active" ? howAContainerStarts(workload) : undefined}
              className="h-full min-h-36 px-6"
            />
          )}
        </ContentTransition>
      </div>
    </div>
  );
}

function InstanceControls({
  workspace,
  workload,
  running,
  statusFilter,
  onStatusFilterChange,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  running: number;
  statusFilter: PodInstanceStatusFilter;
  onStatusFilterChange: (value: PodInstanceStatusFilter) => void;
}) {
  return (
    <div
      className="flex w-full min-w-0 items-center justify-end gap-1 sm:w-auto"
      aria-label="Container controls"
    >
      <ContainerCount workspace={workspace} workload={workload} running={running} />
      <InstanceStatusFilter value={statusFilter} onChange={onStatusFilterChange} />
    </div>
  );
}

function ContainerCount({
  workspace,
  workload,
  running,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  running: number;
}) {
  const configured = workload.scaling?.max_containers ?? running;
  const [draft, setDraft] = useState<number | null>(null);
  const count = draft ?? configured;
  const queryClient = useQueryClient();
  const scale = useMutation({
    ...scaleWorkloadMutationOptions(workspace, workload),
    onSuccess: async () => {
      await invalidateWorkloadState(queryClient, workspace);
      setDraft(null);
      toast.success(`Configured ${countLabel(count, "container")}`);
    },
    onError: (error) => toast.error("Pod could not be scaled", { description: error.message }),
  });

  if (!workloadRunning(workload)) {
    return (
      <div className="text-right text-xs text-muted-foreground">
        <span className="font-mono text-foreground">{configuredContainersLabel(workload)}</span>{" "}
        configured
      </div>
    );
  }

  const changed = draft !== null && count !== configured;
  return (
    <div className="flex min-w-0 items-center gap-1" aria-label="Container count">
      <span className="hidden text-xs text-muted-foreground xl:inline">Containers</span>
      <Button
        type="button"
        variant="outline"
        size="icon-sm"
        aria-label="Decrease containers"
        title="Decrease containers"
        disabled={scale.isPending || count === 0}
        onClick={() => setDraft(Math.max(0, count - 1))}
      >
        <Minus />
      </Button>
      <output
        aria-label="Configured containers"
        aria-live="polite"
        className="font-mono flex h-7 w-10 items-center justify-center rounded-md border border-input bg-muted px-1 text-center text-xs tabular-nums"
      >
        {count}
      </output>
      <Button
        type="button"
        variant="outline"
        size="icon-sm"
        aria-label="Increase containers"
        title="Increase containers"
        disabled={scale.isPending}
        onClick={() => setDraft(count + 1)}
      >
        <Plus />
      </Button>
      <Button
        type="button"
        size="sm"
        className="w-16 gap-1 px-1"
        aria-label="Apply"
        pending={scale.isPending}
        icon={scale.isSuccess ? <Check /> : null}
        disabled={!changed}
        onClick={() => scale.mutate(count)}
      >
        Apply
      </Button>
    </div>
  );
}

function InstanceStatusFilter({
  value,
  onChange,
}: {
  value: PodInstanceStatusFilter;
  onChange: (value: PodInstanceStatusFilter) => void;
}) {
  return (
    <Select
      value={value}
      onValueChange={(next) => {
        if (next === "active" || next === "all") onChange(next);
      }}
    >
      <SelectTrigger aria-label="Container status" size="sm" className="h-7 w-20 px-2 text-xs">
        <SelectValue />
      </SelectTrigger>
      <SelectContent align="end">
        <SelectItem value="active">Active</SelectItem>
        <SelectItem value="all">All</SelectItem>
      </SelectContent>
    </Select>
  );
}

function InstanceListHeader() {
  return (
    <div className="hidden min-h-9 shrink-0 grid-cols-[minmax(7rem,1fr)_5rem_5.5rem_1rem] items-center gap-3 border-b border-border/80 px-3 text-2xs font-medium text-muted-foreground lg:grid">
      <span>Container</span>
      <span>State</span>
      <span>Uptime</span>
      <span className="sr-only">Open</span>
    </div>
  );
}

function InstanceRow({
  workspace,
  container,
  now,
}: {
  workspace: string;
  container: Schemas["Container"];
  now: number;
}) {
  const running = container.state === "ready";
  return (
    <div role="listitem" className="border-b border-border/70 last:border-b-0">
      <Link
        to="/w/$workspace/apps/$app/workloads/$kind/$name/instances/$containerId"
        params={{
          workspace,
          app: container.app,
          kind: "pod",
          name: container.name,
          containerId: container.id,
        }}
        search={true}
        aria-label={`Open container ${container.id}`}
        className="group grid min-h-12 grid-cols-[minmax(8rem,1fr)_auto] items-center gap-x-3 px-3 py-2 text-left outline-none transition-colors hover:bg-accent/55 focus-visible:bg-accent focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring aria-[current=page]:bg-accent lg:grid-cols-[minmax(7rem,1fr)_5rem_5.5rem_1rem]"
      >
        <span className="min-w-0">
          <span className="font-mono block truncate text-sm font-medium" title={container.id}>
            {shortId(container.id)}
          </span>
          <span className="mt-1 block lg:hidden">
            <StatusChip status={container.state} live={running} />
          </span>
        </span>
        <span className="hidden lg:block">
          <StatusChip status={container.state} live={running} />
        </span>
        <span className="font-mono hidden truncate text-xs tabular-nums text-muted-foreground lg:block">
          {podInstanceUptime(container, now)}
        </span>
        <ChevronRight
          className="size-4 justify-self-end text-muted-foreground transition-colors group-hover:text-foreground"
          aria-hidden="true"
        />
      </Link>
    </div>
  );
}

function orderInstances(containers: Schemas["Container"][]): Schemas["Container"][] {
  return [...containers].sort((left, right) => {
    const stateOrder = STATE_RANK[left.state] - STATE_RANK[right.state];
    if (stateOrder !== 0) return stateOrder;
    return right.created_at.localeCompare(left.created_at);
  });
}

const STATE_RANK: Record<Schemas["ContainerState"], number> = {
  ready: 0,
  pending: 1,
  starting: 1,
  draining: 2,
  stopped: 2,
};

function howAContainerStarts(workload: Schemas["Workload"]): string {
  if (workload.app_state === "paused" || workload.state === "paused") {
    return "Resume this app to start a container.";
  }
  if (workload.state === "stopped") return "Start this pod to run a container.";
  return (workload.scaling?.max_containers ?? 0) > 0
    ? "A container starts when this pod gets a connection."
    : "Scale this pod above zero to start a container.";
}

function configuredContainersLabel(workload: Schemas["Workload"]): string {
  const scaling = workload.scaling;
  if (!scaling) return "Not reported";
  if (scaling.min_containers === scaling.max_containers) return String(scaling.max_containers);
  return `${scaling.min_containers}–${scaling.max_containers}`;
}
