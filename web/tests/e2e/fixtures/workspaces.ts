import type { Page } from "@playwright/test";

import type { components } from "../../../src/lib/api/generated/openapi";
import { sessionUser } from "../../../src/test/fixtures";

export type Schemas = components["schemas"];

export async function signIn(page: Page, workspaces: Schemas["Workspace"][]) {
  await page.addInitScript(() => {
    localStorage.setItem("lazycloud_web_token", "session");
  });
  await page.route(/\/v1\//, (route) =>
    route.fulfill({ status: 404, json: { code: "not_found", message: "not mocked" } }),
  );
  await page.route("**/v1/me", (route) =>
    route.fulfill({
      json: {
        user: sessionUser({ display_name: "Test User", is_admin: false }),
        workspaces,
      } satisfies Schemas["Me"],
    }),
  );
  await page.route(workspaceRoute("changes/stream"), (route) =>
    route.fulfill({ contentType: "text/event-stream", body: ": connected\n\n" }),
  );
}

export function workspaceRoute(collection: string): RegExp {
  return new RegExp(`/v1/workspaces/[^/]+/${collection}(?:\\?.*)?$`);
}
