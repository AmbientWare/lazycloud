import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, onTestFinished, vi } from "vitest";

import { WorkspaceContext } from "@/lib/workspace-context";
import { workspace } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";

import { WebhookSettings } from "./WebhookSettings";

const workspaceValue = workspace("workspace-1", "acme");

it("creates a webhook with the address, events and apps the form shows", async () => {
  // The checkbox measures itself, and the app list scrolls its choice into view.
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: () => undefined,
  });
  onTestFinished(() => {
    Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  });
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const created: unknown[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const request = input as Request;
    if (request.method === "POST") {
      created.push(await request.json());
      return Response.json(
        { code: "limit_reached", message: "a workspace holds at most 20 webhooks" },
        { status: 409 },
      );
    }
    if (new URL(request.url).pathname.endsWith("/apps")) {
      return Response.json({
        apps: ["reports", "billing"].map((name) => ({
          id: name,
          name,
          state: "active",
          workloads: 1,
          running_containers: 0,
          created_at: "2026-09-07T00:00:00Z",
        })),
      });
    }
    return Response.json({ webhooks: [] });
  });

  render(
    <WorkspaceContext.Provider value={{ workspace: workspaceValue, workspaces: [workspaceValue] }}>
      <WebhookSettings />
    </WorkspaceContext.Provider>,
    { wrapper: queryClientWrapper() },
  );
  expect(await screen.findByText("No webhooks yet")).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: "Add webhook" }));
  fireEvent.change(screen.getByPlaceholderText("https://example.com/hooks/lazycloud"), {
    target: { value: "https://hooks.acme.dev/lazycloud" },
  });
  fireEvent.click(screen.getByRole("checkbox", { name: /Task failed after its retries/ }));
  fireEvent.click(screen.getByRole("checkbox", { name: /Version stopped starting/ }));
  const addApp = await screen.findByRole("combobox", { name: "Add an app" });
  await vi.waitFor(() => expect(addApp).toBeEnabled());
  fireEvent.keyDown(addApp, { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: "billing" }));
  expect(await screen.findByRole("button", { name: "Remove billing" })).toBeVisible();
  fireEvent.click(
    within(screen.getByRole("form", { name: "New webhook" })).getByRole("button", {
      name: "Add webhook",
    }),
  );

  await vi.waitFor(() =>
    expect(created).toEqual([
      {
        url: "https://hooks.acme.dev/lazycloud",
        events: ["task.failed", "workload.failed"],
        apps: ["billing"],
      },
    ]),
  );
});
