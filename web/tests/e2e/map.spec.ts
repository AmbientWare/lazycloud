import { expect, test } from "@playwright/test";

import { workload, workspace } from "../../src/test/fixtures";
import { signIn, workspaceRoute, type Schemas } from "./fixtures/workspaces";

function idle(app: string): Schemas["Workload"] {
  return workload({ id: `workload-${app}`, app, name: `${app}-job`, running_containers: 0 });
}

test("the map opens folded workloads in place and keeps every app on screen as more are deployed", async ({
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

  const deployed = Array.from({ length: 14 }, (_, index) => `later-${index}`);
  workloads.push(...deployed.map(idle));
  for (const name of deployed) await expect(app(name)).toBeInViewport({ ratio: 0.99 });

  await page.getByRole("button", { name: "first Idle", exact: true }).click();
  await page.getByRole("button", { name: "1 idle workload", exact: true }).click();
  await expect(page.getByRole("link", { name: "first-job Idle" })).toBeInViewport({ ratio: 0.99 });
  await expect(page).toHaveURL(/\/w\/acme\/map\/?$/);
});
