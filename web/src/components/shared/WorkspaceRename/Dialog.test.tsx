import { workspace } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";
import { createElement, useState } from "react";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { WorkspaceRenameDialog } from "./Dialog";

type Rename = { path: string; body: unknown };

function serveRenames(): Rename[] {
  const renames: Rename[] = [];
  vi.stubGlobal("fetch", async (request: Request) => {
    if (request.method !== "PATCH") throw new Error(`Unexpected ${request.method}`);
    const rename = { path: new URL(request.url).pathname, body: await request.json() };
    renames.push(rename);
    return Response.json(workspace("workspace-1", (rename.body as { name: string }).name));
  });
  return renames;
}

describe("workspace rename", () => {
  it.each(["acme", "platform"])(
    "renames %s from the dialog while preserving the viewed resource's workspace",
    async (targetName) => {
      const target = workspace("workspace-1", targetName);
      const renames = serveRenames();
      const root = createRootRoute();
      const workspaceRoute = createRoute({
        getParentRoute: () => root,
        path: "/w/$workspace",
      });
      const resourceRoute = createRoute({
        getParentRoute: () => workspaceRoute,
        path: "apps/$appId",
        component: function ResourcePage() {
          const [open, setOpen] = useState(true);
          return open
            ? createElement(WorkspaceRenameDialog, {
                workspace: target,
                onClose: () => setOpen(false),
              })
            : null;
        },
      });
      const router = createRouter({
        routeTree: root.addChildren([workspaceRoute.addChildren([resourceRoute])]),
        history: createMemoryHistory({
          initialEntries: ["/w/acme/apps/app-1?settings=workspace#details"],
        }),
      });
      render(createElement(RouterProvider, { router }), { wrapper: queryClientWrapper() });
      await act(() => router.load());

      fireEvent.change(screen.getByRole("textbox", { name: "Workspace name" }), {
        target: { value: "renamed" },
      });
      fireEvent.click(screen.getByRole("button", { name: "Rename" }));

      const expectedWorkspace = targetName === "acme" ? "renamed" : "acme";
      await waitFor(() =>
        expect(router.state.location.href).toBe(
          `/w/${expectedWorkspace}/apps/app-1?settings=workspace#details`,
        ),
      );
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
      expect(renames).toEqual([
        { path: `/v1/workspaces/${targetName}`, body: { name: "renamed" } },
      ]);
      router.history.destroy();
    },
  );
});
