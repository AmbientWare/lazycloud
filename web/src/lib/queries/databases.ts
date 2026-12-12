import { queryOptions, type QueryClient } from "@tanstack/react-query";

import { api, notFound, ok, type Schemas } from "@/lib/api/client";

import { allPages } from "./infinite-list";
import { criticalLiveQueryMeta, workspaceQueryKeys } from "./workspace-keys";

const databasePath = (workspace: string, databaseId: string) => ({
  params: { path: { workspace, database: databaseId } },
});

export function databaseOptionsQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.databases.options(workspace),
    queryFn: () =>
      ok(
        api.GET("/v1/workspaces/{workspace}/databases/options", {
          params: { path: { workspace } },
        }),
      ),
    staleTime: 60_000,
  });
}

export function databasesQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.databases.list(workspace),
    queryFn: () =>
      allPages(async (cursor) => {
        const page = await ok(
          api.GET("/v1/workspaces/{workspace}/databases", {
            params: { path: { workspace }, query: { limit: 100, cursor } },
          }),
        );
        return { items: page.databases, next: page.next_cursor };
      }),
    meta: criticalLiveQueryMeta,
  });
}

export function databaseQueryOptions(workspace: string, databaseId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.databases.detail(workspace, databaseId),
    queryFn: ({ signal }) =>
      ok(
        api.GET("/v1/workspaces/{workspace}/databases/{database}", {
          ...databasePath(workspace, databaseId),
          signal,
        }),
      ),
    retry: (failures, error) => !notFound(error) && failures < 2,
    meta: criticalLiveQueryMeta,
  });
}

export function databaseBackupsQueryOptions(workspace: string, databaseId: string | null) {
  return queryOptions({
    queryKey: workspaceQueryKeys.databases.backups(workspace, databaseId),
    queryFn: () =>
      allPages(async (cursor) => {
        const page = await ok(
          api.GET("/v1/workspaces/{workspace}/database-backups", {
            params: {
              path: { workspace },
              query: { database_id: databaseId ?? undefined, limit: 100, cursor },
            },
          }),
        );
        return { items: page.backups, next: page.next_cursor };
      }),
    meta: criticalLiveQueryMeta,
  });
}

export function databaseCredentialsQueryOptions(workspace: string, databaseId: string) {
  return queryOptions({
    queryKey: workspaceQueryKeys.databases.credentials(workspace, databaseId),
    queryFn: () =>
      allPages(async (cursor) => {
        const page = await ok(
          api.GET("/v1/workspaces/{workspace}/databases/{database}/credentials", {
            params: { path: { workspace, database: databaseId }, query: { limit: 100, cursor } },
          }),
        );
        return { items: page.credentials, next: page.next_cursor };
      }),
    meta: criticalLiveQueryMeta,
  });
}

export function createDatabase(workspace: string, body: Schemas["CreateDatabaseRequest"]) {
  return ok(
    api.POST("/v1/workspaces/{workspace}/databases", { params: { path: { workspace } }, body }),
  );
}

export function updateDatabase(
  workspace: string,
  databaseId: string,
  body: Schemas["UpdateDatabaseRequest"],
) {
  return ok(
    api.PATCH("/v1/workspaces/{workspace}/databases/{database}", {
      ...databasePath(workspace, databaseId),
      body,
    }),
  );
}

export function startDatabase(workspace: string, databaseId: string) {
  return ok(
    api.POST(
      "/v1/workspaces/{workspace}/databases/{database}/start",
      databasePath(workspace, databaseId),
    ),
  );
}

export function stopDatabase(workspace: string, databaseId: string) {
  return ok(
    api.POST(
      "/v1/workspaces/{workspace}/databases/{database}/stop",
      databasePath(workspace, databaseId),
    ),
  );
}

export function deleteDatabase(workspace: string, databaseId: string, finalBackup: boolean) {
  return ok(
    api.DELETE("/v1/workspaces/{workspace}/databases/{database}", {
      params: { path: { workspace, database: databaseId }, query: { final_backup: finalBackup } },
    }),
  );
}

export function createDatabaseBackup(workspace: string, databaseId: string) {
  return ok(
    api.POST(
      "/v1/workspaces/{workspace}/databases/{database}/backups",
      databasePath(workspace, databaseId),
    ),
  );
}

export function deleteDatabaseBackup(workspace: string, backup: string) {
  return ok(
    api.DELETE("/v1/workspaces/{workspace}/database-backups/{backup}", {
      params: { path: { workspace, backup } },
    }),
  );
}

const credentialPath = (workspace: string, databaseId: string, credential: string) => ({
  params: { path: { workspace, database: databaseId, credential } },
});

export function createDatabaseCredential(
  workspace: string,
  databaseId: string,
  body: Schemas["CreateDatabaseCredentialRequest"],
) {
  return ok(
    api.POST("/v1/workspaces/{workspace}/databases/{database}/credentials", {
      ...databasePath(workspace, databaseId),
      body,
    }),
  );
}

export function rotateDatabaseCredential(
  workspace: string,
  databaseId: string,
  credential: string,
) {
  return ok(
    api.POST(
      "/v1/workspaces/{workspace}/databases/{database}/credentials/{credential}/rotate",
      credentialPath(workspace, databaseId, credential),
    ),
  );
}

export function deleteDatabaseCredential(
  workspace: string,
  databaseId: string,
  credential: string,
) {
  return ok(
    api.DELETE(
      "/v1/workspaces/{workspace}/databases/{database}/credentials/{credential}",
      credentialPath(workspace, databaseId, credential),
    ),
  );
}

export function refreshDatabaseCredentials(
  queryClient: QueryClient,
  workspace: string,
  databaseId: string,
) {
  return queryClient.invalidateQueries({
    queryKey: workspaceQueryKeys.databases.credentials(workspace, databaseId),
  });
}

export function keepDatabase(
  queryClient: QueryClient,
  workspace: string,
  database: Schemas["Database"],
) {
  queryClient.setQueryData(databaseQueryOptions(workspace, database.id).queryKey, database);
}

export function refreshDatabases(queryClient: QueryClient, workspace: string) {
  return queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.databases.root(workspace) });
}
