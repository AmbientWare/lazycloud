import { useEffect, useMemo, useState } from "react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { Notice } from "@/components/shared/Notice";
import { PanelError } from "@/components/shared/PanelError";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { Skeleton } from "@/components/ui/skeleton";
import { mapsQueryOptions, queuesQueryOptions } from "@/lib/queries/collections";
import { liveContainersQueryOptions } from "@/lib/queries/containers";
import { databasesQueryOptions } from "@/lib/queries/databases";
import { workloadsQueryOptions } from "@/lib/queries/deployments";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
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
  const error = workloads.error ?? live.error;

  return (
    <WorkspacePage title="Map" contentClassName="panel relative rounded-md">
      {error ? (
        <PanelError layout="centered" message={error.message} />
      ) : contents === undefined ? (
        <MapSkeleton />
      ) : (
        <WorkspaceMap contents={contents} depth={depth} onDepthChange={setDepth} />
      )}
      {contents && resources.failed.length > 0 ? (
        <Notice tone="danger" className="absolute top-3 left-3 text-xs">
          Could not load {resources.failed.join(", ")}. Reload the page to try again.
        </Notice>
      ) : null}
    </WorkspacePage>
  );
}

type Resources = { data?: Resource[]; failed: string[] };

function useResources(workspace: string): Resources {
  const databases = useQuery(databasesQueryOptions(workspace));
  const volumes = useQuery(volumesQueryOptions(workspace));
  const disks = useInfiniteQuery(disksQueryOptions(workspace));
  const secrets = useQuery(secretsQueryOptions(workspace));
  const maps = useQuery(mapsQueryOptions(workspace));
  const queues = useQuery(queuesQueryOptions(workspace));
  const { hasNextPage, isFetchingNextPage, isFetchNextPageError, fetchNextPage } = disks;
  useEffect(() => {
    if (hasNextPage && !isFetchingNextPage && !isFetchNextPageError) void fetchNextPage();
  }, [hasNextPage, isFetchingNextPage, isFetchNextPageError, fetchNextPage]);
  const allDisks = useMemo(
    () => (disks.data && !hasNextPage ? selectInfiniteList(disks.data, false).items : undefined),
    [disks.data, hasNextPage],
  );

  return useMemo((): Resources => {
    const lists = [
      {
        label: "databases",
        error: databases.error,
        items: databases.data?.map((database): Resource => ({
          kind: "database",
          name: database.name,
          database,
        })),
      },
      {
        label: "volumes",
        error: volumes.error,
        items: volumes.data?.map((volume): Resource => ({
          kind: "volume",
          name: volume.name,
          volume,
        })),
      },
      {
        label: "disks",
        error: disks.error,
        items: allDisks?.map((disk): Resource => ({ kind: "disk", name: disk.name, disk })),
      },
      {
        label: "secrets",
        error: secrets.error,
        items: secrets.data?.map((secret): Resource => ({
          kind: "secret",
          name: secret.name,
          secret,
        })),
      },
      {
        label: "maps",
        error: maps.error,
        items: maps.data?.map((map): Resource => ({ kind: "map", name: map.name, map })),
      },
      {
        label: "queues",
        error: queues.error,
        items: queues.data?.map((queue): Resource => ({ kind: "queue", name: queue.name, queue })),
      },
    ];
    const failed = lists.filter((list) => !list.items && list.error).map((list) => list.label);
    if (lists.some((list) => !list.items && !list.error)) return { failed };
    return { data: lists.flatMap((list) => list.items ?? []), failed };
  }, [
    databases.data,
    databases.error,
    volumes.data,
    volumes.error,
    allDisks,
    disks.error,
    secrets.data,
    secrets.error,
    maps.data,
    maps.error,
    queues.data,
    queues.error,
  ]);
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
