import { expect, test, type Page } from "@playwright/test";

import { container, workloadDetail, workspace } from "../../src/test/fixtures";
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

const at = "apps/shop/workloads/web/site";

async function mockSite(page: Page) {
  await signIn(page, [workspace("workspace-test", "acme")]);
  await page.route(workspaceRoute(at), (route) =>
    route.fulfill({ json: workloadDetail({ app: "shop", name: "site", kind: "web" }) }),
  );
}

test("a workload shows every container's logs together, or only the one picked", async ({
  page,
}) => {
  await mockSite(page);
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

  await page.goto(`/w/acme/${at}`);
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

test("a container that stopped long ago still shows what it used", async ({ page }) => {
  const stopped = container({
    ...first,
    state: "stopped",
    created_at: "2026-12-01T06:00:00Z",
    stopped_at: "2026-12-01T06:30:00Z",
  });
  await mockSite(page);
  await page.route(workspaceRoute(`containers/${stopped.id}`), (route) =>
    route.fulfill({ json: stopped }),
  );
  await page.route(workspaceRoute(`containers/${stopped.id}/metrics`), (route) => {
    const query = new URL(route.request().url()).searchParams;
    const end = Date.parse(query.get("end") ?? stopped.stopped_at!);
    if (Date.parse(query.get("start")!) >= end) {
      return route.fulfill({
        status: 400,
        json: { code: "invalid_argument", message: "start must be before end" },
      });
    }
    return route.fulfill({
      json: {
        container_id: stopped.id,
        step_seconds: 60,
        cpu_total_millis: 1000,
        memory_total_bytes: 256 * 1024 ** 2,
        points: [
          {
            timestamp: "2026-12-01T06:10:00Z",
            interval_ms: 60_000,
            cpu_millis: 400,
            memory_rss_bytes: 128 * 1024 ** 2,
            memory_swap_bytes: 0,
            network_recv_bytes: 0,
            network_sent_bytes: 0,
            disk_read_bytes: 0,
            disk_write_bytes: 0,
          },
        ],
      } satisfies Schemas["ContainerMetrics"],
    });
  });

  await page.goto(`/w/acme/${at}/instances/${stopped.id}`);
  await expect(page.getByRole("region", { name: "CPU" })).toContainText("0.4 CPU of 1 CPU");
});
