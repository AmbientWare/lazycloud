import { infiniteQueryOptions, queryOptions, type QueryClient } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";

import { allPages, LIST_PAGE_SIZE, nextListCursor } from "./infinite-list";
import { criticalLiveQueryMeta, workspaceQueryKeys } from "./workspace-keys";

export const READ_URL_TTL_SECONDS = 300;

export function secretsQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.storage.secrets(workspace),
    queryFn: () =>
      allPages(async (cursor) => {
        const page = await ok(
          api.GET("/v1/workspaces/{workspace}/secrets", {
            params: { path: { workspace }, query: { limit: 100, cursor } },
          }),
        );
        return { items: page.secrets, next: page.next_cursor };
      }),
    meta: criticalLiveQueryMeta,
  });
}

const secretPath = (workspace: string, secret: string) => ({
  params: { path: { workspace, secret } },
});

export function setSecret(workspace: string, name: string, value: string, exists: boolean) {
  const header = exists ? { "If-Match": "*" as const } : { "If-None-Match": "*" as const };
  return ok(
    api.PUT("/v1/workspaces/{workspace}/secrets/{secret}", {
      params: { path: { workspace, secret: name }, header },
      body: { value },
    }),
  );
}

export async function revealSecretValue(workspace: string, name: string): Promise<string> {
  const revealed = await ok(
    api.GET("/v1/workspaces/{workspace}/secrets/{secret}/value", secretPath(workspace, name)),
  );
  return revealed.value;
}

export function deleteSecret(workspace: string, name: string) {
  return ok(api.DELETE("/v1/workspaces/{workspace}/secrets/{secret}", secretPath(workspace, name)));
}

export function refreshSecrets(queryClient: QueryClient, workspace: string) {
  return queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.storage.secrets(workspace) });
}

export function disksQueryOptions(workspace: string) {
  return infiniteQueryOptions({
    queryKey: workspaceQueryKeys.storage.disks(workspace),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/workspaces/{workspace}/disks", {
          params: {
            path: { workspace },
            query: { limit: LIST_PAGE_SIZE, cursor: pageParam || undefined },
          },
        }),
      );
      return { data: page.disks, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
    meta: criticalLiveQueryMeta,
  });
}

export function deleteDisk(workspace: string, disk: string) {
  return ok(
    api.DELETE("/v1/workspaces/{workspace}/disks/{disk}", {
      params: { path: { workspace, disk } },
    }),
  );
}

export function imagesQueryOptions(workspace: string) {
  return infiniteQueryOptions({
    queryKey: workspaceQueryKeys.storage.images(workspace),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/workspaces/{workspace}/images", {
          params: {
            path: { workspace },
            query: { limit: LIST_PAGE_SIZE, cursor: pageParam || undefined },
          },
        }),
      );
      return { data: page.images, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
    meta: criticalLiveQueryMeta,
  });
}

export function deleteImage(workspace: string, image: string) {
  return ok(
    api.DELETE("/v1/workspaces/{workspace}/images/{image}", {
      params: { path: { workspace, image } },
    }),
  );
}

const volumePath = (workspace: string, volume: string) => ({
  params: { path: { workspace, volume } },
});

export function allDisksQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.storage.allDisks(workspace),
    queryFn: () =>
      allPages(async (cursor) => {
        const page = await ok(
          api.GET("/v1/workspaces/{workspace}/disks", {
            params: { path: { workspace }, query: { limit: 100, cursor } },
          }),
        );
        return { items: page.disks, next: page.next_cursor };
      }),
    meta: criticalLiveQueryMeta,
  });
}

export function volumesQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.storage.volumes(workspace),
    queryFn: () =>
      allPages(async (cursor) => {
        const page = await ok(
          api.GET("/v1/workspaces/{workspace}/volumes", {
            params: { path: { workspace }, query: { limit: 100, cursor } },
          }),
        );
        return { items: page.volumes, next: page.next_cursor };
      }),
    meta: criticalLiveQueryMeta,
  });
}

export function createVolume(workspace: string, name: string) {
  return ok(
    api.POST("/v1/workspaces/{workspace}/volumes", {
      params: { path: { workspace } },
      body: { name },
    }),
  );
}

export function deleteVolume(workspace: string, name: string) {
  return ok(api.DELETE("/v1/workspaces/{workspace}/volumes/{volume}", volumePath(workspace, name)));
}

export function volumeFilesQueryOptions(workspace: string, volume: string, path: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.storage.volumePath(workspace, volume, path),
    queryFn: () =>
      allPages(async (cursor) => {
        const page = await ok(
          api.GET("/v1/workspaces/{workspace}/volumes/{volume}/files", {
            params: {
              ...volumePath(workspace, volume).params,
              query: { path: relativePath(path), limit: 1000, cursor },
            },
          }),
        );
        return { items: page.files, next: page.next_cursor };
      }),
    enabled: Boolean(volume),
    refetchInterval: 30_000,
  });
}

const SINGLE_PUT_BYTES = 64 * 1024 * 1024;
const MIN_PART_BYTES = 16 * 1024 * 1024;
const MAX_PARTS = 10_000;
const PART_CONCURRENCY = 4;

export async function uploadVolumeFile(
  workspace: string,
  volume: string,
  path: string,
  file: File,
): Promise<void> {
  const target = volumePath(workspace, volume);
  const destination = joinRelativePath(path, file.name);
  if (file.size <= SINGLE_PUT_BYTES) {
    const presigned = await ok(
      api.POST("/v1/workspaces/{workspace}/volumes/{volume}/files/url", {
        ...target,
        body: { path: destination, method: "put", expires_seconds: 3600 },
      }),
    );
    await putBytes(presigned.url, file);
    return;
  }

  const mib = 1024 * 1024;
  const partSize = Math.max(MIN_PART_BYTES, Math.ceil(file.size / MAX_PARTS / mib) * mib);
  const upload = await ok(
    api.POST("/v1/workspaces/{workspace}/volumes/{volume}/uploads", {
      ...target,
      body: { path: destination, size_bytes: file.size, part_size_bytes: partSize },
    }),
  );
  try {
    const parts: Schemas["CompletedPart"][] = [];
    const pending = [...upload.parts];
    const worker = async () => {
      for (let part = pending.shift(); part; part = pending.shift()) {
        const etag = await putBytes(
          part.url,
          file.slice(part.offset, part.offset + part.size_bytes),
        );
        if (!etag) throw new Error("The object store did not return the part's ETag.");
        parts.push({ number: part.number, etag });
      }
    };
    await Promise.all(Array.from({ length: PART_CONCURRENCY }, worker));
    parts.sort((left, right) => left.number - right.number);
    await ok(
      api.POST("/v1/workspaces/{workspace}/volumes/{volume}/uploads/complete", {
        ...target,
        body: { path: upload.path, upload_id: upload.upload_id, parts },
      }),
    );
  } catch (error) {
    await ok(
      api.POST("/v1/workspaces/{workspace}/volumes/{volume}/uploads/abort", {
        ...target,
        body: { path: upload.path, upload_id: upload.upload_id },
      }),
    ).catch(() => undefined);
    throw error;
  }
}

async function putBytes(url: string, body: Blob): Promise<string | null> {
  const response = await fetch(url, { method: "PUT", body });
  if (!response.ok) throw new Error(`Upload failed (${response.status} ${response.statusText})`);
  return response.headers.get("ETag");
}

export function deleteVolumePath(workspace: string, volume: string, path: string) {
  return ok(
    api.DELETE("/v1/workspaces/{workspace}/volumes/{volume}/files", {
      params: { ...volumePath(workspace, volume).params, query: { path: relativePath(path) } },
    }),
  );
}

export async function volumeDownloadUrl(
  workspace: string,
  volume: string,
  path: string,
): Promise<string> {
  const presigned = await ok(
    api.POST("/v1/workspaces/{workspace}/volumes/{volume}/files/url", {
      ...volumePath(workspace, volume),
      body: {
        path: relativePath(path),
        method: "get",
        expires_seconds: READ_URL_TTL_SECONDS,
        download: true,
      },
    }),
  );
  return presigned.url;
}

function relativePath(path: string): string {
  return path.replace(/^\/+|\/+$/g, "");
}

function joinRelativePath(path: string, name: string): string {
  const relative = relativePath(path);
  return relative ? `${relative}/${name}` : name;
}

export function refreshVolumes(queryClient: QueryClient, workspace: string, volume?: string) {
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.storage.volumes(workspace) }),
    volume === undefined
      ? undefined
      : queryClient.invalidateQueries({
          queryKey: workspaceQueryKeys.storage.volumePath(workspace, volume),
        }),
  ]);
}
