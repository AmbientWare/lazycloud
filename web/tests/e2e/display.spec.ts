import { expect, test } from "@playwright/test";

import { formatDuration } from "../../src/lib/format";
import { formatCostNanos } from "../../src/lib/money";
import { workspace } from "../../src/test/fixtures";
import { signIn, workspaceRoute, type Schemas } from "./fixtures/workspaces";

const timeZone = "America/Los_Angeles";
const locale = Intl.DateTimeFormat().resolvedOptions().locale;
test.use({ timezoneId: timeZone, locale });

const taskId = "01a27221-b0ce-7e39-8c64-1f2600000001";
const containerId = "01a27221-b0ce-7e39-8c64-1f2600000003";
const created = "2026-12-11T06:26:58Z";
const started = "2026-12-11T06:27:00Z";
const finished = "2026-12-11T06:28:30.500Z";
const spent = 1_234_567_890_123;

const task: Schemas["Task"] = {
  id: taskId,
  app: "square_app",
  function: "square",
  release_id: "01a27221-b0ce-7e39-8c64-1f2600000002",
  version: 3,
  status: "succeeded",
  attempts: 1,
  max_attempts: 1,
  preemptions: 0,
  root_task_id: taskId,
  created_at: created,
  started_at: started,
  finished_at: finished,
};

function local(value: string, options: Intl.DateTimeFormatOptions): string {
  return new Intl.DateTimeFormat("en-US", { timeZone, ...options }).format(new Date(value));
}

test("times show on the viewer's clock, and results, durations and money as the app formats them", async ({
  page,
}) => {
  await signIn(page, [workspace("workspace-test", "acme")]);
  await page.route(workspaceRoute("tasks"), (route) =>
    route.fulfill({ json: { tasks: [task] } satisfies Schemas["TaskPage"] }),
  );
  await page.route(workspaceRoute(`tasks/${taskId}`), (route) => route.fulfill({ json: task }));
  await page.route(workspaceRoute(`tasks/${taskId}/result`), (route) =>
    route.fulfill({
      json: { value: { squared: 144 } } satisfies Schemas["Payload"],
    }),
  );
  await page.route(workspaceRoute(`tasks/${taskId}/logs`), (route) =>
    route.fulfill({
      contentType: "application/x-ndjson",
      body: `${JSON.stringify({ id: 1, task_id: taskId, container_id: containerId, attempt: 1, stream: "stdout", time: started, data: "squaring" })}\n`,
    }),
  );
  await page.route(/\/v1\/billing\/cost-series\?/, (route) => {
    const query = new URL(route.request().url()).searchParams;
    return route.fulfill({
      json: {
        start: query.get("start")!,
        end: query.get("end")!,
        bucket: "day",
        currency: "USD",
        cost_nanos: spent,
        subscription_credit_nanos: 0,
        sections: [],
        intervals: [],
      } satisfies Schemas["UsageCostSeries"],
    });
  });
  await page.route(workspaceRoute("changes/stream"), (route) =>
    route.fulfill({ contentType: "text/event-stream", body: ": connected\n\n" }),
  );

  await page.goto(`/w/acme/tasks/${taskId}`);
  const activity = page.getByRole("region", { name: "Activity" });
  await expect(activity.locator("time").first()).toHaveAttribute(
    "title",
    new Date(created).toLocaleString(locale, { timeZone }),
  );
  await expect(
    activity
      .getByText(formatDuration(Date.parse(finished) - Date.parse(started)), { exact: true })
      .first(),
  ).toBeVisible();
  await expect(activity.getByText('"squared": 144')).toBeVisible();

  await activity.getByRole("tab", { name: "Logs" }).click();
  const log = activity.getByRole("list", { name: "Log output" });
  await expect(log).toContainText("squaring");
  await expect(log.locator("time")).toHaveText(
    local(started, { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" }),
  );
  await expect(log).toContainText(
    local(started, { month: "short", day: "numeric", year: "numeric" }),
  );

  await page.goto("/w/acme/usage");
  await expect(page.getByRole("region", { name: "Spend" })).toContainText(
    formatCostNanos(spent, "USD"),
  );
});
