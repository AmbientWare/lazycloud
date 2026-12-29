import { useQuery } from "@tanstack/react-query";
import { createFileRoute, Navigate } from "@tanstack/react-router";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { Skeleton } from "@/components/ui/skeleton";
import { taskQueryOptions } from "@/lib/queries/tasks";
import { taskLink } from "@/lib/task-link";
import { useWorkspace } from "@/lib/workspace-context";

export const Route = createFileRoute("/w/$workspace/tasks_/$taskId")({
  component: TaskByIdRoute,
  errorComponent: RouteErrorFallback,
});

/** Finds the workload of a task known only by its id, and goes there. */
function TaskByIdRoute() {
  const { taskId } = Route.useParams();
  const { workspace } = useWorkspace();
  const task = useQuery(taskQueryOptions(workspace.name, taskId));

  if (task.data) {
    const { id, app, function: name } = task.data.task;
    return (
      <Navigate {...taskLink(workspace.name, { id, app, kind: "function", name })} replace />
    );
  }
  return (
    <WorkspacePage title="Task" pending={task.isPending}>
      {task.isError ? (
        <ApiErrorNotice
          error={task.error}
          title="Task could not be loaded"
          onRetry={() => void task.refetch()}
          retrying={task.isFetching}
          className="panel max-w-lg rounded-md"
        />
      ) : (
        <Skeleton className="h-full min-h-80 w-full" aria-hidden="true" />
      )}
    </WorkspacePage>
  );
}
