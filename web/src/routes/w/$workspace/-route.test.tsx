import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { act, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { clearStoredAuthToken, setStoredAuthToken } from "@/lib/auth";
import { useWorkspace } from "@/lib/workspace-context";
import { stubFetch } from "@/test/fetch";
import { sessionUser, workspace } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";

import { Route as WorkspaceRoute } from "./route";

vi.mock("@/components/shared/AppShell", () => ({
  AppShell: function Shell() {
    return <p>Shell for {useWorkspace().workspace.name}</p>;
  },
}));
vi.mock("@/components/shared/WorkspaceLiveUpdates", () => ({
  WorkspaceLiveUpdatesProvider: ({ children }: { children: ReactNode }) => children,
}));

const fetchMock = stubFetch();

beforeEach(() => {
  setStoredAuthToken("session");
});

afterEach(() => {
  clearStoredAuthToken();
});

it("calls a workspace the session does not list not found and offers the ones it does", async () => {
  fetchMock.mockImplementation(async () => Response.json(me([workspace("id-dev", "dev")])));
  await renderWorkspace("research");

  expect(await screen.findByText("Workspace not found")).toBeVisible();
  expect(screen.getByRole("link", { name: "dev" })).toBeVisible();
});

async function renderWorkspace(name: string) {
  const root = createRootRoute({ component: Outlet });
  const layout = createRoute({
    getParentRoute: () => root,
    path: "/w/$workspace",
    component: WorkspaceRoute.options.component,
  });
  const apps = createRoute({ getParentRoute: () => layout, path: "/apps" });
  const router = createRouter({
    routeTree: root.addChildren([layout.addChildren([apps])]),
    history: createMemoryHistory({ initialEntries: [`/w/${name}`] }),
  });
  render(<RouterProvider router={router} />, { wrapper: queryClientWrapper() });
  await act(() => router.load());
}

function me(workspaces: Schemas["Workspace"][]): Schemas["Me"] {
  return {
    user: sessionUser({ is_admin: false }),
    workspaces,
  };
}
