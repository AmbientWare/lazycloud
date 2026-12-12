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
    const kept = workspace("workspace-2", "kept", {
      deletable: false,
      undeletable_message: "its owner's last workspace cannot be deleted",
    });
    return { workspace: mine, workspaces: [mine, kept] };
  },
}));
vi.mock("@/components/shared/WorkspaceDeletion/context", () => ({
  useWorkspaceDeletion: () => ({ begin: vi.fn() }),
}));

function openMenu() {
  render(<WorkspaceSwitcher />);
  fireEvent.keyDown(screen.getByRole("button", { name: "Workspace" }), { key: "Enter" });
}

it("offers a new workspace to an account that is not a platform administrator", () => {
  openMenu();

  expect(screen.getByRole("menuitem", { name: "Create workspace" })).toBeVisible();
});

it.each([
  ["mine", false, null],
  ["kept", true, "its owner's last workspace cannot be deleted"],
] as const)(
  "enables Delete on %s only when the server says the caller may delete it",
  (name, disabled, title) => {
    openMenu();
    fireEvent.keyDown(screen.getByRole("menuitem", { name: `Manage ${name} workspace` }), {
      key: "ArrowRight",
    });

    const remove = screen.getByRole("menuitem", { name: "Delete" });
    expect(remove.hasAttribute("data-disabled")).toBe(disabled);
    expect(remove.getAttribute("title")).toBe(title);
  },
);
