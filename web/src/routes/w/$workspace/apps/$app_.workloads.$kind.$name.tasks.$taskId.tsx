import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { isWorkloadKind } from "@/lib/queries/deployments";
import { useWorkspace } from "@/lib/workspace-context";

import { TaskPane } from "./-workloads/TaskPane";

export const Route = createFileRoute(
  "/w/$workspace/apps/$app_/workloads/$kind/$name/tasks/$taskId",
)({
  component: TaskPaneRoute,
  errorComponent: RouteErrorFallback,
});

function TaskPaneRoute() {
  const { app, kind, name, taskId } = Route.useParams();
  const { workspace } = useWorkspace();
  if (!isWorkloadKind(kind)) return null;
  return (
    <TaskPane
      key={taskId}
      workspace={workspace.name}
      workload={{ app, kind, name }}
      taskId={taskId}
    />
  );
}
