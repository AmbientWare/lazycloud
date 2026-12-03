import { api, ok, type Schemas } from "@/lib/api/client";

export function createWorkspace(
  name: string,
  connectionId: string | null,
): Promise<Schemas["Workspace"]> {
  return ok(
    api.POST("/v1/workspaces", {
      body: connectionId === null ? { name } : { name, cloud: "aws" },
    }),
  );
}

export async function deleteWorkspace(workspaceName: string): Promise<null> {
  await ok(
    api.DELETE("/v1/workspaces/{workspace}", {
      params: { path: { workspace: workspaceName } },
    }),
  );
  return null;
}

export function updateWorkspace(
  workspaceName: string,
  name: string,
): Promise<Schemas["Workspace"]> {
  return ok(
    api.PATCH("/v1/workspaces/{workspace}", {
      params: { path: { workspace: workspaceName } },
      body: { name: name.trim() },
    }),
  );
}
