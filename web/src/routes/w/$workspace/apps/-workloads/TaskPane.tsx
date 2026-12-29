import { useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { Ban, Loader2, RotateCcw } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { Artifacts } from "@/components/shared/Artifacts";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { ContainerMetricsCharts } from "@/components/shared/ContainerMetricsCharts";
import { PanelErrorBoundary } from "@/components/shared/ErrorBoundary";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { LiveDuration, LiveRelativeTime } from "@/components/shared/LiveTime";
import { LogViewer } from "@/components/shared/LogViewer";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { ShellButton } from "@/components/shared/ShellDialog";
import { StatusChip } from "@/components/shared/StatusChip";
import { TaskPendingNotice } from "@/components/shared/TaskPendingNotice";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatDuration, shortId } from "@/lib/format";
import { containerMetricsQueryOptions } from "@/lib/queries/containers";
import {
  cancelTask,
  failureText,
  isRequest,
  requestQueryOptions,
  rerunTask,
  rowFacts,
  servesRequests,
  taskFinished,
  taskQueryOptions,
  type TaskRow,
} from "@/lib/queries/tasks";
import { workspaceQueryKeys, type WorkloadRef } from "@/lib/queries/workspace-keys";
import { taskLink } from "@/lib/task-link";

import { AllActivityLink } from "./AllActivityLink";
import { ResultBody } from "./ResultBody";
import { StatCell } from "./StatCell";
import { TaskTimeline } from "./TaskTimeline";
import { PhaseBar } from "./TaskTimeline/PhaseBar";

/** One task or request: how it went, what its container used meanwhile, and what it wrote. */
export function TaskPane({
  workspace,
  workload,
  taskId,
}: {
  workspace: string;
  workload: WorkloadRef;
  taskId: string;
}) {
  const request = servesRequests(workload.kind);
  const task = useQuery({ ...taskQueryOptions(workspace, taskId), enabled: !request });
  const record = useQuery({ ...requestQueryOptions(workspace, taskId), enabled: request });
  const read = request ? record : task;
  const row: TaskRow | undefined = request ? record.data : task.data?.task;

  if (row) {
    return (
      <>
        <TaskSummary
          workspace={workspace}
          workload={workload}
          row={row}
          notice={
            read.isError ? (
              <ApiErrorNotice
                error={read.error}
                title="Task updates interrupted"
                onRetry={() => void read.refetch()}
                retrying={read.isFetching}
                compact
                className="border-b border-warning/30 bg-warning/5"
              />
            ) : null
          }
        />
        <TaskMetrics workspace={workspace} workload={workload} row={row} />
        <TaskInspector workspace={workspace} row={row} result={task.data?.result ?? null} />
      </>
    );
  }
  return (
    <Panel
      title={request ? "Request" : "Task"}
      pending={read.isPending}
      action={<AllActivityLink workspace={workspace} workload={workload} />}
      className="min-h-80 flex-1"
      contentClassName="p-4"
    >
      {read.isPending ? (
        <Skeleton className="h-40 w-full" aria-hidden="true" />
      ) : (
        <ApiErrorNotice
          error={read.error ?? new Error("Task could not be loaded")}
          title="Task could not be loaded"
          onRetry={() => void read.refetch()}
          retrying={read.isFetching}
        />
      )}
    </Panel>
  );
}

function TaskSummary({
  workspace,
  workload,
  row,
  notice,
}: {
  workspace: string;
  workload: WorkloadRef;
  row: TaskRow;
  notice: ReactNode;
}) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [cancelling, setCancelling] = useState(false);
  const facts = rowFacts(row);
  const task = isRequest(row) ? null : row;
  const finished = taskFinished(facts.status);

  const cancel = useMutation({
    mutationFn: () => cancelTask(workspace, row.id),
    onSuccess: () => {
      setCancelling(false);
      void queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.tasks.detail(workspace, row.id),
      });
    },
  });
  const rerun = useMutation({
    mutationFn: () => rerunTask(workspace, row.id),
    onSuccess: (created) => {
      void queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.tasks.lists(workspace) });
      void navigate(
        taskLink(workspace, {
          id: created.id,
          app: created.app,
          kind: "function",
          name: created.function,
        }),
      );
    },
  });

  return (
    <Panel
      className="shrink-0"
      title={
        <span className="flex min-w-0 items-center gap-2.5">
          <span className="truncate" title={row.id}>
            {isRequest(row) ? `${row.method} ${row.path}` : `Task ${shortId(row.id)}`}
          </span>
          <span aria-live="polite" className="shrink-0">
            <StatusChip status={facts.status} live={facts.status === "running"} />
          </span>
        </span>
      }
      action={
        <div className="flex shrink-0 items-center gap-2">
          {task && facts.status === "running" && row.container_id ? (
            <ShellButton containerId={row.container_id} running />
          ) : null}
          {task && finished ? (
            <Button
              variant="outline"
              size="sm"
              disabled={rerun.isPending}
              aria-busy={rerun.isPending}
              onClick={() => rerun.mutate()}
            >
              {rerun.isPending ? (
                <Loader2 className="size-3 animate-spin" />
              ) : (
                <RotateCcw className="size-3" />
              )}
              {rerun.isPending ? "Starting" : "Rerun"}
            </Button>
          ) : null}
          {task && !finished ? (
            <Button
              variant="destructive"
              size="sm"
              onClick={() => {
                cancel.reset();
                setCancelling(true);
              }}
            >
              <Ban className="size-3" />
              Cancel
            </Button>
          ) : null}
          <AllActivityLink workspace={workspace} workload={workload} />
        </div>
      }
    >
      {notice}
      <ActionError error={rerun.isError ? rerun.error.message : null} className="px-3 pt-2" />
      {task ? <TaskPendingNotice task={task} /> : null}
      <div className="grid grid-cols-2 sm:grid-cols-[1.6fr_repeat(4,1fr)]">
        <StatCell label="Requested" value={<LiveRelativeTime value={facts.createdAt} />} />
        {isRequest(row) ? (
          <>
            <StatCell label="Duration" value={formatDuration(row.duration_ms)} />
            <StatCell label="Answer" value={row.status} />
            <StatCell label="Sent" value={formatBytes(row.response_bytes)} />
          </>
        ) : (
          <>
            <StatCell
              label="Queued"
              value={
                <LiveDuration
                  startedAt={facts.createdAt}
                  finishedAt={facts.startedAt ?? facts.finishedAt}
                />
              }
            />
            <StatCell
              label="Execution"
              value={<LiveDuration startedAt={facts.startedAt} finishedAt={facts.finishedAt} />}
            />
            <StatCell
              label="Attempt"
              value={
                `${Math.max(row.attempts, 1)}/${row.max_attempts}` +
                (row.preemptions > 0 ? `, ${row.preemptions} preempted` : "")
              }
            />
          </>
        )}
        <StatCell label="Version" value={row.version ? `v${row.version}` : "Not deployed"} />
      </div>
      {task ? (
        <div className="border-t border-border">
          <PhaseBar
            workspace={workspace}
            containerId={row.container_id}
            createdAt={facts.createdAt}
            startedAt={facts.startedAt}
            finishedAt={facts.finishedAt}
            live={!finished}
          />
        </div>
      ) : null}
      <ConfirmDialog
        open={cancelling}
        onCancel={() => setCancelling(false)}
        title={`Cancel ${facts.name}?`}
        description={`Task ${row.id} stops where it is and does not run again. Tasks waiting on it fail.`}
        cancelLabel="Keep task"
        confirmLabel="Cancel task"
        icon={<Ban />}
        pending={cancel.isPending}
        error={cancel.error}
        onConfirm={() => cancel.mutate()}
      />
    </Panel>
  );
}

const MINUTE_MS = 60_000;

/** The whole minutes around a run: older metrics are kept per minute. */
function runWindow({ startedAt, finishedAt }: ReturnType<typeof rowFacts>) {
  if (!startedAt) return null;
  const start = Math.floor(Date.parse(startedAt) / MINUTE_MS) * MINUTE_MS;
  return {
    start: new Date(start).toISOString(),
    end: finishedAt
      ? new Date(Math.ceil(Date.parse(finishedAt) / MINUTE_MS + 1) * MINUTE_MS).toISOString()
      : undefined,
  };
}

function TaskMetrics({
  workspace,
  workload: { app, kind, name },
  row,
}: {
  workspace: string;
  workload: WorkloadRef;
  row: TaskRow;
}) {
  const facts = rowFacts(row);
  const containerId = row.container_id;
  const window = runWindow(facts);
  const metrics = useQuery({
    ...containerMetricsQueryOptions(
      workspace,
      containerId ?? "",
      facts.status === "running",
      window,
    ),
    enabled: containerId !== undefined && window !== null,
  });
  return (
    <Panel
      title="Container"
      className="shrink-0"
      contentClassName="p-3"
      action={
        containerId ? (
          <Link
            to="/w/$workspace/apps/$app/workloads/$kind/$name/instances/$containerId"
            params={{ workspace, app, kind, name, containerId }}
            title={containerId}
            aria-label={`Show container ${containerId}`}
            className="interactive-link font-mono text-xs text-brand"
          >
            {shortId(containerId)}
          </Link>
        ) : null
      }
    >
      {!containerId || !window ? (
        <PanelEmpty
          message={
            taskFinished(facts.status) ? "It did not run in a container" : "Waiting for a container"
          }
          className="h-24"
        />
      ) : metrics.isError ? (
        <PanelError message={metrics.error.message} layout="centered" />
      ) : (
        <PanelErrorBoundary title="Metrics could not be displayed">
          <ContainerMetricsCharts
            metrics={metrics.data}
            pending={metrics.isPending}
            showIo={false}
            compact
            className="sm:grid-cols-2"
          />
        </PanelErrorBoundary>
      )}
    </Panel>
  );
}

function TaskInspector({
  workspace,
  row,
  result,
}: {
  workspace: string;
  row: TaskRow;
  result: Schemas["Payload"] | null;
}) {
  const task = isRequest(row) ? null : row;
  const error = task?.failure ? failureText(task.failure) : null;
  return (
    <Tabs
      key={row.id}
      defaultValue={error || result ? "result" : "logs"}
      className="panel flex min-h-80 flex-1 flex-col overflow-hidden rounded-md"
    >
      <LinearTabsList ariaLabel="Task details" className="shrink-0 bg-card px-2">
        <LinearTab value="logs">Logs</LinearTab>
        {task ? <LinearTab value="result">Result</LinearTab> : null}
        {task ? <LinearTab value="artifacts">Artifacts</LinearTab> : null}
        <LinearTab value="trace">Trace</LinearTab>
      </LinearTabsList>
      <TabsContent value="logs" className="m-0 min-h-0 flex-1 overflow-hidden">
        <PanelErrorBoundary title="Logs could not be displayed">
          <LogViewer
            workspace={workspace}
            source={task ? { task: row.id } : { request: row.id }}
            className="h-full min-h-0"
          />
        </PanelErrorBoundary>
      </TabsContent>
      <TabsContent value="result" className="m-0 min-h-0 flex-1 overflow-auto">
        <PanelErrorBoundary title="Result could not be displayed">
          <ResultBody error={error} result={result} />
        </PanelErrorBoundary>
      </TabsContent>
      <TabsContent value="artifacts" className="m-0 min-h-0 flex-1 overflow-auto">
        <PanelErrorBoundary title="Artifacts could not be displayed">
          <Artifacts taskId={row.id} />
        </PanelErrorBoundary>
      </TabsContent>
      <TabsContent value="trace" className="m-0 min-h-0 flex-1 overflow-auto">
        <PanelErrorBoundary title="Trace could not be displayed">
          <TaskTimeline workspace={workspace} row={row} />
        </PanelErrorBoundary>
      </TabsContent>
    </Tabs>
  );
}
