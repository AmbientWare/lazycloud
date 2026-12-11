import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { workspace } from "@/test/fixtures";

import { WorkspaceSwitcher } from "./WorkspaceSwitcher";

vi.mock("@tanstack/react-router", () => ({
  useRouter: () => ({ history: { push: vi.fn() } }),
  useRouterState: () => "/w/mine/map",
}));
vi.mock("@/lib/workspace-context", () => ({
  useWorkspace: () => {
    const mine = workspace("workspace-1", "mine");
    return { workspace: mine, workspaces: [mine] };
  },
}));
vi.mock("@/components/shared/WorkspaceDeletion/context", () => ({
  useWorkspaceDeletion: () => ({
    availability: () => ({ allowed: true }),
    begin: vi.fn(),
    canDelete: () => true,
  }),
}));

it("offers a new workspace to an account that is not a platform administrator", () => {
  render(<WorkspaceSwitcher />);

  fireEvent.keyDown(screen.getByRole("button", { name: "Workspace" }), { key: "Enter" });

  expect(screen.getByRole("menuitem", { name: "Create workspace" })).toBeVisible();
});
