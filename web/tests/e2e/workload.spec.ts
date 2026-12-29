import { expect, test } from "@playwright/test";

import { container, workload, workspace } from "../../src/test/fixtures";
import { signIn, workspaceRoute, type Schemas } from "./fixtures/workspaces";

const first = container({ id: "01a27221-b0ce-4e39-8c64-1f2600000001", app: "shop", name: "site" });
const second = container({ id: "01a27221-b0ce-4e39-8c64-1f2600000002", app: "shop", name: "site" });

const line = (id: number, from: Schemas["Container"], data: string) =>
  `${JSON.stringify({
    id,
    container_id: from.id,
    stream: "stdout",
    time: "2026-12-11T06:27:00Z",
    data,
  } satisfies Schemas["ContainerLogEntry"])}\n`;

test("a workload shows every container's logs together, or only the one picked", async ({
  page,
}) => {
  const site = workload({ app: "shop", name: "site", kind: "web" });
  const at = "apps/shop/workloads/web/site";
  await signIn(page, [workspace("workspace-test", "acme")]);
  await page.route(workspaceRoute("changes/stream"), (route) =>
    route.fulfill({ contentType: "text/event-stream", body: ": connected\n\n" }),
  );
  await page.route(workspaceRoute(at), (route) =>
    route.fulfill({
      json: {
        workload: site,
        release: {
          id: "01a27221-b0ce-4e39-8c64-1f2600000003",
          name: site.name,
          created_at: site.created_at,
          spec: {
            kind: "web",
            name: site.name,
            source: {},
            image: {},
            resources: { cpu_millis: 1000, memory_mib: 256 },
          },
        },
      } as Schemas["WorkloadDetail"],
    }),
  );
  await page.route(workspaceRoute("containers"), (route) =>
    route.fulfill({ json: { containers: [first, second] } satisfies Schemas["ContainerPage"] }),
  );
  const answers = {
    [`${at}/output`]: line(1, first, "from the first") + line(2, second, "from the second"),
    [`containers/${second.id}/output`]: line(2, second, "from the second"),
  };
  for (const [path, body] of Object.entries(answers)) {
    await page.route(workspaceRoute(path), (route) =>
      route.fulfill({ contentType: "application/x-ndjson", body }),
    );
  }
  await page.route(workspaceRoute(`containers/${second.id}`), (route) =>
    route.fulfill({ json: second }),
  );

  await page.goto("/w/acme/apps/shop/workloads/web/site");
  const activity = page.getByRole("region", { name: "Activity" });
  const log = activity.getByRole("list", { name: "Log output" });
  await expect(log).toContainText("from the first");
  await expect(log).toContainText("from the second");

  await activity.getByRole("button", { name: "Choose a container" }).click();
  await page.getByPlaceholder("Search by container id").fill("0002");
  await page.getByRole("option").click();
  await expect(log).toContainText("from the second");
  await expect(log).not.toContainText("from the first");

  await activity.getByRole("link", { name: "Show all" }).click();
  await expect(log).toContainText("from the first");
});
