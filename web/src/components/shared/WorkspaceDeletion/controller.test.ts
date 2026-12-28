import { sessionUser, workspace } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { QueryClient } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { currentSessionQueryOptions } from "@/lib/queries/auth";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { useWorkspaceDeletionController } from "./controller";

describe("workspace deletion controller", () => {
  it("deletes a workspace once its name is typed and keeps what other workspaces cached", async () => {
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
      deleteCommand,
      lastWorkspaceName: target.name,
      queryClient,
      rememberWorkspaceName,
      replacePath,
      workspaces: [sibling, target],
    });

    act(() => result.current.begin(target, true));
    act(() => result.current.setConfirmation("researc"));
    await act(async () => result.current.submit());
    expect(deleteCommand).not.toHaveBeenCalled();
    act(() => result.current.setConfirmation(target.name));
    act(() => result.current.submit());

    await waitFor(() => expect(result.current.open).toBe(false));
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

  it("asks to confirm deleting only a workspace the server says the caller may delete", () => {
    const kept = workspace("workspace-1", "kept", {
      deletable: false,
      undeletable_message: "its owner's last workspace cannot be deleted",
    });
    const spare = workspace("workspace-2", "spare");
    const { result } = renderController({
      lastWorkspaceName: null,
      queryClient: testQueryClient(),
      rememberWorkspaceName: vi.fn(),
      replacePath: vi.fn(),
      workspaces: [kept, spare],
    });

    act(() => result.current.begin(kept, false));
    expect(result.current.open).toBe(false);
    act(() => result.current.begin(spare, false));
    expect(result.current.open).toBe(true);
    expect(result.current.target?.workspace).toBe(spare);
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
