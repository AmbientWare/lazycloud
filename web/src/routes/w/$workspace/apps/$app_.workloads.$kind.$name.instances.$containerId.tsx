import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { isWorkloadKind } from "@/lib/queries/deployments";
import { useWorkspace } from "@/lib/workspace-context";

import { ContainerPane } from "./-workloads/ContainerPane";
import { DEFAULT_RANGE } from "./-workloads/metric-search";

export const Route = createFileRoute(
  "/w/$workspace/apps/$app_/workloads/$kind/$name/instances/$containerId",
)({
  component: ContainerPaneRoute,
  errorComponent: RouteErrorFallback,
});

function ContainerPaneRoute() {
  const { app, kind, name, containerId } = Route.useParams();
  const { range = DEFAULT_RANGE } = Route.useSearch();
  const { workspace } = useWorkspace();
  if (!isWorkloadKind(kind)) return null;
  return (
    <ContainerPane
      key={containerId}
      workspace={workspace.name}
      workload={{ app, kind, name }}
      containerId={containerId}
      range={range}
    />
  );
}
