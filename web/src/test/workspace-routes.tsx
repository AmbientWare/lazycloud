import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
  type AnyRoute,
} from "@tanstack/react-router";
import { act, render } from "@testing-library/react";
import type { QueryClient } from "@tanstack/react-query";

import { WorkspaceContext } from "@/lib/workspace-context";

import { workspace } from "./fixtures";
import { queryClientWrapper } from "./query-client";

/** Renders file routes under the workspace `dev`, each at its path below /w/dev, and opens `path`. */
export async function renderWorkspaceRoutes(
  path: string,
  routes: Record<string, AnyRoute>,
  queryClient?: QueryClient,
) {
  const current = workspace("workspace-1", "dev");
  const root = createRootRoute({ component: Outlet });
  const layout = createRoute({
    getParentRoute: () => root,
    path: "/w/$workspace",
    component: () => (
      <WorkspaceContext.Provider value={{ workspace: current, workspaces: [current] }}>
        <Outlet />
      </WorkspaceContext.Provider>
    ),
  });
  const children = Object.entries(routes).map(([at, route]) =>
    route.update({ id: at, path: at, getParentRoute: () => layout } as never),
  );
  const router = createRouter({
    routeTree: root.addChildren([layout.addChildren(children)]),
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(<RouterProvider router={router} />, { wrapper: queryClientWrapper(queryClient) });
  await act(() => router.load());
  return router;
}
