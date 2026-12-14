import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it, onTestFinished, vi } from "vitest";

import { SessionContext } from "@/components/shared/AuthGate/session";
import { deferred } from "@/test/deferred";
import { sessionUser, workspace } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";

import { useWorkspaceDeletion } from "./context";
import { WorkspaceDeletionProvider } from ".";

const research = workspace("workspace-2", "research");
const kept = workspace("workspace-1", "kept");

function DeleteResearch() {
  const deletion = useWorkspaceDeletion();
  return (
    <button type="button" onClick={() => deletion.begin(research, true)}>
      Delete research
    </button>
  );
}

it("keeps the workspace name in the confirmation from the request until it has closed", async () => {
  const exitAnimation = document.createElement("style");
  exitAnimation.textContent = '[role="dialog"][data-state="closed"] { animation-name: fade-out; }';
  document.head.append(exitAnimation);
  onTestFinished(() => exitAnimation.remove());
  const response = deferred<Response>();
  vi.stubGlobal("fetch", () => response.promise);
  const root = createRootRoute({
    component: () => (
      <SessionContext.Provider
        value={{ user: sessionUser(), workspaces: [kept, research], logout: () => undefined }}
      >
        <WorkspaceDeletionProvider>
          <DeleteResearch />
        </WorkspaceDeletionProvider>
      </SessionContext.Provider>
    ),
  });
  const router = createRouter({
    routeTree: root,
    history: createMemoryHistory({ initialEntries: ["/w/research/map"] }),
  });
  render(<RouterProvider router={router} />, { wrapper: queryClientWrapper() });
  await act(() => router.load());

  fireEvent.click(await screen.findByRole("button", { name: "Delete research" }));
  const dialog = screen.getByRole("dialog");
  expect(dialog).toHaveAccessibleName("Delete research?");
  fireEvent.change(screen.getByRole("textbox", { name: "Workspace name" }), {
    target: { value: "research" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Delete permanently" }));
  expect(dialog).toHaveAccessibleName("Delete research?");

  await act(async () => response.resolve(new Response(null, { status: 204 })));
  expect(router.state.location.pathname).toBe("/w/kept/map");
  expect(dialog).toHaveAttribute("data-state", "closed");
  expect(dialog).toHaveAccessibleName("Delete research?");
});
