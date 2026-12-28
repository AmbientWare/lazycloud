import { mutationOptions, queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import type { operations } from "@/lib/api/generated/openapi";

import { criticalLiveQueryMeta, workspaceQueryKeys } from "./workspace-keys";
import { LIST_PAGE_SIZE } from "./infinite-list";

export async function listSandboxes(
  workspace: string,
  query: operations["listSandboxes"]["parameters"]["query"],
  signal?: AbortSignal,
): Promise<Schemas["Sandbox"][]> {
  const page = await ok(
    api.GET("/v1/workspaces/{workspace}/sandboxes", {
      params: { path: { workspace }, query },
      signal,
    }),
  );
  return page.sandboxes;
}

export function sandboxesQueryOptions(workspace: string, app: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.sandboxes.list(workspace, app, LIST_PAGE_SIZE),
    queryFn: ({ signal }) => listSandboxes(workspace, { app, limit: LIST_PAGE_SIZE }, signal),
    meta: criticalLiveQueryMeta,
  });
}

export function sandboxStatsQueryOptions(workspace: string, app: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.sandboxes.stats(workspace, app),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/sandboxes/stats", {
          params: { path: { workspace }, query: { app } },
          signal,
        }),
      ),
    meta: criticalLiveQueryMeta,
  });
}

export function sandboxProcessesQueryOptions(workspace: string, containerId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.sandboxes.processes(workspace, containerId),
    queryFn: async ({ signal }) => {
      const list = await ok(
        api.GET("/v1/workspaces/{workspace}/containers/{container}/processes", {
          params: { path: { workspace, container: containerId } },
          signal,
        }),
      );
      return list.processes;
    },
    refetchInterval: 5_000,
  });
}

export function sandboxPortsQueryOptions(workspace: string, containerId: string, enabled: boolean) {
  return queryOptions({
    queryKey: workspaceQueryKeys.sandboxes.ports(workspace, containerId),
    queryFn: async ({ signal }) => {
      const list = await ok(
        api.GET("/v1/workspaces/{workspace}/containers/{container}/ports", {
          params: { path: { workspace, container: containerId } },
          signal,
        }),
      );
      return list.ports;
    },
    enabled,
    refetchInterval: enabled ? 10_000 : false,
  });
}

export function killSandboxProcessMutationOptions(workspace: string, containerId: string) {
  return mutationOptions({
    mutationFn: (process: string) =>
      ok(
        api.POST("/v1/workspaces/{workspace}/containers/{container}/processes/{process}/kill", {
          params: { path: { workspace, container: containerId, process } },
          body: {},
        }),
      ),
  });
}

const SAVE_WAIT_SECONDS = 25;

export function createSandboxImageMutationOptions(workspace: string, containerId: string) {
  return mutationOptions({
    mutationFn: async () => {
      let image = await ok(
        api.POST("/v1/workspaces/{workspace}/containers/{container}/filesystem-images", {
          params: { path: { workspace, container: containerId } },
        }),
      );
      while (image.state === "publishing") {
        image = await ok(
          api.GET("/v1/workspaces/{workspace}/filesystem-images/{filesystem_image}", {
            params: {
              path: { workspace, filesystem_image: image.id },
              query: { wait_seconds: SAVE_WAIT_SECONDS },
            },
          }),
        );
      }
      if (!image.image_id) {
        throw new Error(image.failure ?? "The image could not be published");
      }
      return image.image_id;
    },
  });
}

export function snapshotSandboxMemoryMutationOptions(workspace: string, containerId: string) {
  return mutationOptions({
    mutationFn: async () => {
      let snapshot = await ok(
        api.POST("/v1/workspaces/{workspace}/containers/{container}/snapshots", {
          params: { path: { workspace, container: containerId } },
          body: {},
        }),
      );
      while (snapshot.state === "pending") {
        snapshot = await ok(
          api.GET("/v1/workspaces/{workspace}/memory-snapshots/{snapshot}", {
            params: {
              path: { workspace, snapshot: snapshot.id },
              query: { wait_seconds: SAVE_WAIT_SECONDS },
            },
          }),
        );
      }
      if (snapshot.state === "failed") {
        throw new Error(snapshot.failure ?? "The snapshot failed");
      }
      return snapshot.id;
    },
  });
}
