import { createFileRoute, Outlet } from "@tanstack/react-router";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { PanelError } from "@/components/shared/PanelError";
import { TaskTable } from "@/components/shared/TaskTable";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import type { Schemas } from "@/lib/api/client";
import { countLabel } from "@/lib/format";
import { appsQueryOptions } from "@/lib/queries/apps";
import {
  selectTaskList,
  taskMetricsQueryOptions,
  tasksInfiniteQueryOptions,
} from "@/lib/queries/tasks";
import { workloadsQueryOptions } from "@/lib/queries/deployments";
import { useWorkspace } from "@/lib/workspace-context";
import { pickOption } from "@/lib/utils";

const TASK_STATUSES: readonly Schemas["TaskStatus"][] = [
  "queued",
  "running",
  "succeeded",
  "failed",
  "cancelled",
];

type TasksSearch = {
  status?: Schemas["TaskStatus"];
  app?: string;
  workload?: string;
  version?: number;
};

export const Route = createFileRoute("/w/$workspace/tasks")({
  validateSearch: (search: Record<string, unknown>): TasksSearch => ({
    status: pickOption(search.status, TASK_STATUSES),
    app: typeof search.app === "string" && search.app ? search.app : undefined,
    workload: typeof search.workload === "string" && search.workload ? search.workload : undefined,
    version:
      typeof search.version === "number" && Number.isInteger(search.version) && search.version > 0
        ? search.version
        : undefined,
  }),
  component: TasksPage,
  errorComponent: RouteErrorFallback,
});

function TasksPage() {
  const { workspace } = useWorkspace();
  const search = Route.useSearch();
  const navigate = Route.useNavigate();

  const tasks = useInfiniteQuery(
    tasksInfiniteQueryOptions(
      workspace.name,
      {
        status: search.status,
        app: search.app,
        function: search.workload,
        version: search.version,
      },
      100,
    ),
  );
  const apps = useQuery(appsQueryOptions(workspace.name));
  const workloads = useQuery({
    ...workloadsQueryOptions(workspace.name, search.app),
    enabled: Boolean(search.app),
  });
  const appNames = (apps.data ?? []).map((app) => app.name);
  const workloadNames = search.app
    ? (workloads.data ?? [])
        .filter((workload) => workload.kind === "function")
        .map((workload) => workload.name)
    : [];
  // The metrics cannot be narrowed to one version, so that filter shows no totals.
  const metrics = useQuery({
    ...taskMetricsQueryOptions(workspace.name, 24, { app: search.app, function: search.workload }),
    enabled: search.version === undefined,
  });
  const taskList = selectTaskList(tasks.data, tasks.hasNextPage);

  const setSearch = (patch: Partial<TasksSearch>) => {
    void navigate({ search: (previous: TasksSearch) => ({ ...previous, ...patch }) });
  };

  return (
    <div className="flex h-full min-h-0 flex-col overflow-hidden">
      <WorkspacePage
        title="Tasks"
        description={
          metrics.data ? (
            <PageFacts
              items={[
                ...(search.status
                  ? [
                      `${metrics.data.status_counts[search.status].toLocaleString()} ${search.status}`,
                    ]
                  : [
                      countLabel(metrics.data.total, "task"),
                      countLabel(metrics.data.status_counts.failed, "failed", "failed"),
                    ]),
                "last 24 hours",
              ]}
            />
          ) : null
        }
      >
        <section
          className="panel flex h-full min-h-0 flex-col overflow-hidden rounded-md"
          aria-label="Tasks"
        >
          <div
            data-tasks-toolbar=""
            className="flex min-h-12 shrink-0 items-center gap-3 overflow-x-auto border-b border-border px-3 py-2"
          >
            <div data-tasks-filters="" className="flex shrink-0 items-center gap-2">
              <FilterSelect
                label="Status"
                value={search.status}
                options={TASK_STATUSES}
                allLabel="All statuses"
                onChange={(status) => setSearch({ status })}
              />
              <FilterSelect
                label="App"
                value={search.app}
                options={appNames}
                allLabel="All apps"
                onChange={(app) => setSearch({ app, workload: undefined, version: undefined })}
              />
              <FilterSelect
                label="Workload"
                value={search.workload}
                options={workloadNames}
                allLabel="All workloads"
                onChange={(workload) => setSearch({ workload, version: undefined })}
              />
              {search.version ? (
                <div className="flex shrink-0 items-center gap-2 border-l border-border pl-3 text-xs text-muted-foreground">
                  <span>Version {search.version}</span>
                  <button
                    type="button"
                    className="text-brand hover:underline"
                    onClick={() => setSearch({ version: undefined })}
                  >
                    Clear
                  </button>
                </div>
              ) : null}
            </div>
          </div>
          {tasks.isError && !tasks.isFetchNextPageError ? (
            <PanelError message={tasks.error.message} layout="centered" />
          ) : (
            <TaskTable
              tasks={tasks.isPending ? undefined : taskList.items}
              taskLink={(taskId) => ({
                to: "/w/$workspace/tasks/$taskId",
                params: { workspace: workspace.name, taskId },
                search,
              })}
              emptyMessage={
                search.status || search.app || search.workload || search.version
                  ? "No tasks match these filters"
                  : "No tasks yet. Run a function to see its tasks here."
              }
              continuation={
                <InfiniteScrollBoundary
                  nextCursor={taskList.nextCursor}
                  query={tasks}
                  resourceLabel="tasks"
                />
              }
            />
          )}
        </section>
      </WorkspacePage>

      <Outlet />
    </div>
  );
}

function FilterSelect<T extends string>({
  label,
  value,
  options,
  allLabel,
  onChange,
}: {
  label: string;
  value: T | undefined;
  options: readonly T[];
  allLabel: string;
  onChange: (value: T | undefined) => void;
}) {
  return (
    <Select
      value={value ?? "all"}
      onValueChange={(next) => onChange(next === "all" ? undefined : (next as T))}
    >
      <SelectTrigger aria-label={label} className="h-7 w-36 text-xs">
        <SelectValue />
      </SelectTrigger>
      <SelectContent align="end">
        <SelectItem value="all">{allLabel}</SelectItem>
        {options.map((option) => (
          <SelectItem key={option} value={option}>
            {option}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
