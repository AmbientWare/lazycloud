import { mutationOptions, queryOptions } from "@tanstack/react-query";

import { api, ok } from "@/lib/api/client";
import { downloadBlob } from "@/lib/files";

import { workspaceQueryKeys } from "./workspace-keys";

export const CONTAINER_FILE_LIST_LIMIT = 1000;

export const CONTAINER_FILE_PREVIEW_BYTES = 256 * 1024;

export const CONTAINER_FILE_IMAGE_PREVIEW_BYTES = 8 * 1024 * 1024;

export function containerFilesQueryOptions(workspace: string, containerId: string, path: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.files(workspace, containerId, path),
    queryFn: async ({ signal }) => {
      const list = await ok(
        api.GET("/v1/workspaces/{workspace}/containers/{container}/files", {
          params: {
            path: { workspace, container: containerId },
            query: { path: path || "/", limit: CONTAINER_FILE_LIST_LIMIT },
          },
          signal,
        }),
      );
      // A filesystem that records no modification time reports the Unix epoch.
      const files = list.files.map((file) =>
        file.mod_time && Date.parse(file.mod_time) <= 0 ? { ...file, mod_time: undefined } : file,
      );
      return { ...list, files };
    },
    refetchInterval: 15_000,
  });
}

export async function saveContainerFile(
  workspace: string,
  containerId: string,
  path: string,
  filename: string,
): Promise<void> {
  const blob = await ok(
    api.GET("/v1/workspaces/{workspace}/containers/{container}/files/content", {
      params: { path: { workspace, container: containerId }, query: { path } },
      parseAs: "blob",
    }),
  );
  downloadBlob(filename, blob as Blob);
}

export function containerFilePreviewQueryOptions(
  workspace: string,
  containerId: string,
  path: string,
  maxBytes: number,
) {
  return queryOptions({
    queryKey: workspaceQueryKeys.containers.filePreview(workspace, containerId, path, maxBytes),
    queryFn: async ({ signal }) => {
      const result = await api.GET(
        "/v1/workspaces/{workspace}/containers/{container}/files/content",
        {
          params: {
            path: { workspace, container: containerId },
            query: { path, max_bytes: maxBytes, truncate: true },
          },
          parseAs: "arrayBuffer",
          signal,
        },
      );
      const bytes = await ok(Promise.resolve(result));
      return {
        bytes: new Uint8Array(bytes as ArrayBuffer),
        truncated: result.response.headers.get("Lazycloud-Truncated") === "true",
      };
    },
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
    retry: false,
  });
}

export function uploadContainerFileMutationOptions(workspace: string, containerId: string) {
  return mutationOptions({
    mutationFn: ({ path, file }: { path: string; file: File }) =>
      ok(
        api.PUT("/v1/workspaces/{workspace}/containers/{container}/files/content", {
          params: { path: { workspace, container: containerId }, query: { path } },
          body: "",
          bodySerializer: () => file,
          headers: { "Content-Type": "application/octet-stream" },
        }),
      ),
  });
}

export function deleteContainerFileMutationOptions(workspace: string, containerId: string) {
  return mutationOptions({
    mutationFn: (path: string) =>
      ok(
        api.DELETE("/v1/workspaces/{workspace}/containers/{container}/files", {
          params: { path: { workspace, container: containerId }, query: { path } },
        }),
      ),
  });
}
