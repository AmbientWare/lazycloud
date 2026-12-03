import { lazy, Suspense, useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { PanelError } from "@/components/shared/PanelError";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { Skeleton } from "@/components/ui/skeleton";
import { liveContainersQueryOptions } from "@/lib/queries/containers";
import { workloadsQueryOptions } from "@/lib/queries/deployments";
import { useWorkspace } from "@/lib/workspace-context";

import { useLingeringContainers } from "./-components/lingering";
import type { MapDepth, WorkspaceContents } from "./-components/graph";

const WorkspaceMap = lazy(() =>
  import("./-components/WorkspaceMap").then((module) => ({ default: module.WorkspaceMap })),
);

export const Route = createFileRoute("/w/$workspace/map/")({
  component: MapPage,
  errorComponent: RouteErrorFallback,
});

function MapPage() {
  const { workspace } = useWorkspace();
  const [depth, setDepth] = useState<MapDepth>(2);
  const workloads = useQuery(workloadsQueryOptions(workspace.name));
  const live = useQuery(liveContainersQueryOptions(workspace.name, depth > 1));
  const containers = useLingeringContainers(live.data);

  const contents = useMemo(
    (): WorkspaceContents | undefined =>
      workloads.data && { workspace, workloads: workloads.data, containers },
    [workspace, workloads.data, containers],
  );
  const error = workloads.error ?? live.error;

  return (
    <WorkspacePage title="Map" contentClassName="panel rounded-md">
      {error ? (
        <PanelError layout="centered" message={error.message} />
      ) : contents === undefined ? (
        <MapSkeleton />
      ) : (
        <Suspense fallback={<MapSkeleton />}>
          <WorkspaceMap contents={contents} depth={depth} onDepthChange={setDepth} />
        </Suspense>
      )}
    </WorkspacePage>
  );
}

function MapSkeleton() {
  return (
    <div className="flex h-full items-center gap-20 p-12" aria-busy="true">
      <Skeleton className="h-14 w-56" />
      <div className="flex flex-col gap-3">
        <Skeleton className="h-14 w-56" />
        <Skeleton className="h-14 w-56" />
        <Skeleton className="h-14 w-56" />
      </div>
    </div>
  );
}
