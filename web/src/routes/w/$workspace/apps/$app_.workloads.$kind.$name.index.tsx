import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { isWorkloadKind, workloadQueryOptions } from "@/lib/queries/deployments";
import type { WorkloadRef } from "@/lib/queries/workspace-keys";
import { useWorkspace } from "@/lib/workspace-context";

import { DEFAULT_RANGE } from "./-workloads/metric-search";
import { WorkloadPane } from "./-workloads/WorkloadPane";

export const Route = createFileRoute("/w/$workspace/apps/$app_/workloads/$kind/$name/")({
  component: WorkloadPaneRoute,
  errorComponent: RouteErrorFallback,
});

function WorkloadPaneRoute() {
  const { app, kind, name } = Route.useParams();
  return isWorkloadKind(kind) ? <LoadedWorkloadPane address={{ app, kind, name }} /> : null;
}

function LoadedWorkloadPane({ address }: { address: WorkloadRef }) {
  const { range = DEFAULT_RANGE } = Route.useSearch();
  const { workspace } = useWorkspace();
  const detail = useQuery(workloadQueryOptions(workspace.name, address));
  if (!detail.data) return null;
  return <WorkloadPane workspace={workspace.name} workload={detail.data.workload} range={range} />;
}
