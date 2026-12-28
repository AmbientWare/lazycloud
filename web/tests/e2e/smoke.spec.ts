import { expect, test } from "@playwright/test";

import { workspace } from "../../src/test/fixtures";
import { signIn, workspaceRoute } from "./fixtures/workspaces";

test("dashboard entry opens the last workspace used, and every screen size can switch it", async ({
  page,
}) => {
  await signIn(page, [workspace("workspace-test", "acme"), workspace("workspace-second", "beta")]);
  await page.route(workspaceRoute("changes/stream"), (route) =>
    route.fulfill({ contentType: "text/event-stream", body: ": connected\n\n" }),
  );
  await page.goto("/dashboard");
  await expect(page).toHaveURL(/\/w\/acme\/map\/?$/);

  const mobile = page.viewportSize()!.width < 1024;
  const nav = page.getByRole("navigation", {
    name: mobile ? "Mobile navigation" : "Main navigation",
  });
  await nav.getByRole("link", { name: "Apps" }).click();
  await expect(page).toHaveURL(/\/w\/acme\/apps\/?$/);

  await page.getByRole("button", { name: "Workspace", exact: true }).click();
  await page.getByRole("menuitem", { name: "beta", exact: true }).click();
  await expect(page).toHaveURL(/\/w\/beta\/apps\/?$/);

  await page.goto("/dashboard");
  await expect(page).toHaveURL(/\/w\/beta\/map\/?$/);
});
