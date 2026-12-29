import { expect, test } from "@playwright/test";

import { workload, workspace } from "../../src/test/fixtures";
import { signIn, workspaceRoute, type Schemas } from "./fixtures/workspaces";

function idle(app: string): Schemas["Workload"] {
  return workload({ id: `workload-${app}`, app, name: `${app}-job` });
}

test("the map opens an app in place, keeps apps on screen as more are deployed and folds a long list", async ({
  page,
}) => {
  const workloads = [idle("first")];
  await signIn(page, [workspace("workspace-test", "acme")]);
  await page.route(workspaceRoute("workloads"), (route) =>
    route.fulfill({ json: { workloads } satisfies Schemas["WorkloadPage"] }),
  );
  await page.route(workspaceRoute("containers"), (route) =>
    route.fulfill({ json: { containers: [] } satisfies Schemas["ContainerPage"] }),
  );
  await page.route(workspaceRoute("changes/stream"), (route) =>
    route.fulfill({ contentType: "text/event-stream", body: "event: reset\ndata: {}\n\n" }),
  );
  await page.goto("/w/acme/map");

  const app = (name: string) => page.getByRole("link", { name: `Open ${name}`, exact: true });
  await expect(app("first")).toBeInViewport({ ratio: 0.99 });

  const deployed = Array.from({ length: 11 }, (_, index) => `later-${index}`);
  workloads.push(...deployed.map(idle));
  for (const name of deployed) await expect(app(name)).toBeInViewport({ ratio: 0.99 });

  workloads.push(...Array.from({ length: 30 }, (_, index) => idle(`many-${index}`)));
  const more = page.getByRole("button", { name: "30 more apps" });
  await expect(more).toBeInViewport({ ratio: 0.99 });
  await expect(app("many-0")).toHaveCount(0);
  await more.click();
  await expect(app("many-0")).toBeInViewport({ ratio: 0.99 });

  await page.getByRole("button", { name: "Close all" }).click();
  await page.getByRole("button", { name: "first", exact: true }).click();
  await expect(page.getByRole("link", { name: "first-job" })).toBeInViewport({ ratio: 0.99 });
  await expect(page).toHaveURL(/\/w\/acme\/map\/?$/);
});
