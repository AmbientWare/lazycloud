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
import type { ReactNode } from "react";

import { WorkspaceContext } from "@/lib/workspace-context";

import { workspace } from "./fixtures";
import { queryClientWrapper } from "./query-client";

const dev = workspace("workspace-1", "dev");

function inDevWorkspace(children: ReactNode) {
  return (
    <WorkspaceContext.Provider value={{ workspace: dev, workspaces: [dev] }}>
      {children}
    </WorkspaceContext.Provider>
  );
}

/** Renders `ui` in the workspace `dev`. */
export function renderInWorkspace(ui: ReactNode, queryClient?: QueryClient) {
  return render(inDevWorkspace(ui), { wrapper: queryClientWrapper(queryClient) });
}

/** Renders file routes under the workspace `dev`, each at its path below /w/dev, and opens `path`. */
export async function renderWorkspaceRoutes(
  path: string,
  routes: Record<string, AnyRoute>,
  queryClient?: QueryClient,
) {
  const root = createRootRoute({ component: Outlet });
  const layout = createRoute({
    getParentRoute: () => root,
    path: "/w/$workspace",
    component: () => inDevWorkspace(<Outlet />),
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
