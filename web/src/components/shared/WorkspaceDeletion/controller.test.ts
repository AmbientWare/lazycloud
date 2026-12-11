import { sessionUser, workspace } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { QueryClient } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { currentSessionQueryOptions } from "@/lib/queries/auth";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { useWorkspaceDeletionController } from "./controller";

describe("workspace deletion controller", () => {
  it("removes only the accepted workspace and preserves global and sibling state", async () => {
    const target = workspace("workspace-2", "research");
    const sibling = workspace("workspace-1", "default");
    const queryClient = testQueryClient();
    const replacePath = vi.fn();
    const rememberWorkspaceName = vi.fn();
    const deleteCommand = vi.fn().mockResolvedValue(null);
    queryClient.setQueryData(currentSessionQueryOptions().queryKey, {
      user: sessionUser(),
      workspaces: [sibling, target],
    });
    queryClient.setQueryData(workspaceQueryKeys.apps.root(target.name), ["target"]);
    queryClient.setQueryData(workspaceQueryKeys.apps.root(sibling.name), ["sibling"]);
    queryClient.setQueryData(["global", "health"], "healthy");
    const { result } = renderController({
      canManage: true,
      deleteCommand,
      lastWorkspaceName: target.name,
      queryClient,
      rememberWorkspaceName,
      replacePath,
      workspaces: [sibling, target],
    });

    act(() => result.current.begin(target, true));
    act(() => result.current.setConfirmation(target.name));
    act(() => result.current.submit());

    await waitFor(() => expect(result.current.target).toBeNull());
    expect(deleteCommand).toHaveBeenCalledWith(target.name);
    expect(queryClient.getQueryData(currentSessionQueryOptions().queryKey)).toEqual({
      user: sessionUser(),
      workspaces: [sibling],
    });
    expect(queryClient.getQueryData(workspaceQueryKeys.apps.root(target.name))).toBeUndefined();
    expect(queryClient.getQueryData(workspaceQueryKeys.apps.root(sibling.name))).toEqual([
      "sibling",
    ]);
    expect(queryClient.getQueryData(["global", "health"])).toBe("healthy");
    expect(rememberWorkspaceName).toHaveBeenCalledWith(sibling.name);
    expect(replacePath).toHaveBeenCalledWith("/w/default/map");
  });

  it("lets an account that is not a platform administrator delete only a workspace it owns", () => {
    const owned = workspace("workspace-1", "mine");
    const joined = workspace("workspace-2", "shared", { role: "administrator" });
    const { result } = renderController({
      canManage: false,
      lastWorkspaceName: null,
      queryClient: testQueryClient(),
      rememberWorkspaceName: vi.fn(),
      replacePath: vi.fn(),
      workspaces: [owned, joined],
    });

    expect(result.current.availability(owned).allowed).toBe(true);
    expect(result.current.availability(joined).allowed).toBe(false);
  });
});

function renderController({
  queryClient,
  ...options
}: Parameters<typeof useWorkspaceDeletionController>[0] & {
  queryClient: QueryClient;
}) {
  return renderHook(() => useWorkspaceDeletionController(options), {
    wrapper: queryClientWrapper(queryClient),
  });
}
