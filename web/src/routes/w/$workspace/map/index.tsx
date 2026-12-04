import { useMemo, useState } from "react";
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
import { WorkspaceMap } from "./-components/WorkspaceMap";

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
      workloads.data && containers && { workspace, workloads: workloads.data, containers },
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
        <WorkspaceMap contents={contents} depth={depth} onDepthChange={setDepth} />
      )}
    </WorkspacePage>
  );
}

function MapSkeleton() {
  return (
    <div className="flex h-full flex-col items-center justify-center gap-18" aria-busy="true">
      <Skeleton className="h-14 w-62" />
      <div className="flex gap-10">
        <Skeleton className="h-14 w-62" />
        <Skeleton className="h-14 w-62 max-md:hidden" />
        <Skeleton className="h-14 w-62 max-lg:hidden" />
      </div>
    </div>
  );
}
