import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { Notice } from "@/components/shared/Notice";
import { PanelError } from "@/components/shared/PanelError";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { workspaceActivityQueryOptions } from "@/lib/queries/apps";
import { mapsQueryOptions, queuesQueryOptions } from "@/lib/queries/collections";
import { liveContainersQueryOptions } from "@/lib/queries/containers";
import { databasesQueryOptions } from "@/lib/queries/databases";
import { workloadsQueryOptions } from "@/lib/queries/deployments";
import {
  allDisksQueryOptions,
  secretsQueryOptions,
  volumesQueryOptions,
} from "@/lib/queries/storage";
import { useWorkspace } from "@/lib/workspace-context";

import { useLingeringContainers } from "./-components/lingering";
import type { Resource, WorkspaceContents } from "./-components/graph";
import { WorkspaceMap } from "./-components/WorkspaceMap";

export const Route = createFileRoute("/w/$workspace/map/")({
  component: MapPage,
  errorComponent: RouteErrorFallback,
});

function MapPage() {
  const { workspace } = useWorkspace();
  const workloads = useQuery(workloadsQueryOptions(workspace.name));
  const live = useQuery(liveContainersQueryOptions(workspace.name));
  const containers = useLingeringContainers(live.data);
  const resources = useResources(workspace.name);
  const activity = useQuery(workspaceActivityQueryOptions(workspace.name));
  const failedTasks = useMemo(() => failedByApp(activity.data), [activity.data]);

  const contents = useMemo(
    (): WorkspaceContents | undefined =>
      workloads.data &&
      containers &&
      resources.data && {
        workspace,
        workloads: workloads.data,
        containers,
        resources: resources.data,
        failedTasks,
      },
    [workspace, workloads.data, containers, resources.data, failedTasks],
  );
  const failed = [
    ...(workloads.error ? ["workloads"] : []),
    ...(live.error ? ["containers"] : []),
    ...resources.failed,
    ...(activity.isFetched && !activity.data ? ["failed tasks"] : []),
  ];
  const error = contents ? null : (workloads.error ?? live.error);

  return (
    <WorkspacePage title="Map" contentClassName="panel relative rounded-md">
      {error ? (
        <PanelError layout="centered" message={error.message} />
      ) : contents === undefined ? (
        <MapSkeleton />
      ) : (
        <WorkspaceMap key={workspace.id} contents={contents} />
      )}
      {contents && failed.length > 0 ? (
        <Notice tone="danger" className="absolute top-3 left-3 text-xs">
          Could not load {failed.join(", ")}. Reload the page to try again.
        </Notice>
      ) : null}
    </WorkspacePage>
  );
}

function failedByApp(activity: Schemas["TaskActivity"] | undefined): ReadonlyMap<string, number> {
  return new Map(
    activity?.series.map((series) => [
      series.app,
      series.buckets.reduce((total, bucket) => total + bucket.status_counts.failed, 0),
    ]),
  );
}

type Resources = { data?: Resource[]; failed: string[] };

function useResources(workspace: string): Resources {
  const databases = useQuery(databasesQueryOptions(workspace));
  const volumes = useQuery(volumesQueryOptions(workspace));
  const disks = useQuery(allDisksQueryOptions(workspace));
  const secrets = useQuery(secretsQueryOptions(workspace));
  const maps = useQuery(mapsQueryOptions(workspace));
  const queues = useQuery(queuesQueryOptions(workspace));
  return useMemo((): Resources => {
    const lists = [
      {
        label: "databases",
        settled: databases.isFetched,
        items: databases.data?.map((database): Resource => ({
          kind: "database",
          name: database.name,
          database,
        })),
      },
      {
        label: "volumes",
        settled: volumes.isFetched,
        items: volumes.data?.map((volume): Resource => ({
          kind: "volume",
          name: volume.name,
          volume,
        })),
      },
      {
        label: "disks",
        settled: disks.isFetched,
        items: disks.data?.map((disk): Resource => ({ kind: "disk", name: disk.name, disk })),
      },
      {
        label: "secrets",
        settled: secrets.isFetched,
        items: secrets.data?.map((secret): Resource => ({
          kind: "secret",
          name: secret.name,
          secret,
        })),
      },
      {
        label: "maps",
        settled: maps.isFetched,
        items: maps.data?.map((map): Resource => ({ kind: "map", name: map.name, map })),
      },
      {
        label: "queues",
        settled: queues.isFetched,
        items: queues.data?.map((queue): Resource => ({ kind: "queue", name: queue.name, queue })),
      },
    ];
    const failed = lists.filter((list) => list.settled && !list.items).map((list) => list.label);
    if (lists.some((list) => !list.settled)) return { failed };
    return { data: lists.flatMap((list) => list.items ?? []), failed };
  }, [
    databases.data,
    databases.isFetched,
    volumes.data,
    volumes.isFetched,
    disks.data,
    disks.isFetched,
    secrets.data,
    secrets.isFetched,
    maps.data,
    maps.isFetched,
    queues.data,
    queues.isFetched,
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
