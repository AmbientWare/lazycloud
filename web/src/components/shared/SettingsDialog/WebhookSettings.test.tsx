import { fireEvent, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { apiError } from "@/test/fetch";
import { stubResizeObserver } from "@/test/resize-observer";
import { stubScrollIntoView } from "@/test/scroll-into-view";
import { renderInWorkspace } from "@/test/workspace-routes";

import { WebhookSettings } from "./WebhookSettings";

it("creates a webhook with the address, events and apps the form shows", async () => {
  stubScrollIntoView();
  stubResizeObserver();
  const created: unknown[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const request = input as Request;
    if (request.method === "POST") {
      created.push(await request.json());
      return apiError(409, "limit_reached", "a workspace holds at most 20 webhooks");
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

  renderInWorkspace(<WebhookSettings />);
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
