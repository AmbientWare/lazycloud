import { useMemo, useState } from "react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { PanelError } from "@/components/shared/PanelError";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { Skeleton } from "@/components/ui/skeleton";
import { mapsQueryOptions, queuesQueryOptions } from "@/lib/queries/collections";
import { liveContainersQueryOptions } from "@/lib/queries/containers";
import { databasesQueryOptions } from "@/lib/queries/databases";
import { workloadsQueryOptions } from "@/lib/queries/deployments";
import { disksQueryOptions, secretsQueryOptions, volumesQueryOptions } from "@/lib/queries/storage";
import { useWorkspace } from "@/lib/workspace-context";

import { useLingeringContainers } from "./-components/lingering";
import type { MapDepth, Resource, WorkspaceContents } from "./-components/graph";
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
  const resources = useResources(workspace.name);

  const contents = useMemo(
    (): WorkspaceContents | undefined =>
      workloads.data &&
      containers &&
      resources.data && {
        workspace,
        workloads: workloads.data,
        containers,
        resources: resources.data,
      },
    [workspace, workloads.data, containers, resources.data],
  );
  const error = workloads.error ?? live.error ?? resources.error;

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

function useResources(workspace: string): { data?: Resource[]; error: Error | null } {
  const databases = useQuery(databasesQueryOptions(workspace));
  const volumes = useQuery(volumesQueryOptions(workspace));
  const disks = useInfiniteQuery(disksQueryOptions(workspace));
  const secrets = useQuery(secretsQueryOptions(workspace));
  const maps = useQuery(mapsQueryOptions(workspace));
  const queues = useQuery(queuesQueryOptions(workspace));
  const data = useMemo((): Resource[] | undefined => {
    if (
      !databases.data ||
      !volumes.data ||
      !disks.data ||
      !secrets.data ||
      !maps.data ||
      !queues.data
    ) {
      return undefined;
    }
    return [
      ...databases.data.map((database): Resource => ({
        kind: "database",
        name: database.name,
        database,
      })),
      ...volumes.data.map((volume): Resource => ({
        kind: "volume",
        name: volume.name,
        usedBy: volume.used_by,
      })),
      ...disks.data.pages.flatMap((page) =>
        page.data.map((disk): Resource => ({ kind: "disk", name: disk.name, disk })),
      ),
      ...secrets.data.map((secret): Resource => ({
        kind: "secret",
        name: secret.name,
        usedBy: secret.used_by,
      })),
      ...maps.data.map((map): Resource => ({ kind: "map", name: map.name, map })),
      ...queues.data.map((queue): Resource => ({ kind: "queue", name: queue.name, queue })),
    ];
  }, [databases.data, volumes.data, disks.data, secrets.data, maps.data, queues.data]);
  return {
    data,
    error:
      databases.error ??
      volumes.error ??
      disks.error ??
      secrets.error ??
      maps.error ??
      queues.error,
  };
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
