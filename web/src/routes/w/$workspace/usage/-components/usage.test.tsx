import { createFileRoute } from "@tanstack/react-router";
import { fireEvent, screen, within } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { stubFetch } from "@/test/fetch";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { UsageRows } from "./UsageRows";

const fetchMock = stubFetch();

const window = { start: "2026-12-01T00:00:00Z", end: "2027-01-01T00:00:00Z" };
const hello = {
  workspace_id: "00000000-0000-4000-8000-000000000001",
  workspace_name: "dev",
  workspace_deleted: false,
  app_id: "00000000-0000-4000-8000-000000000002",
  workload_id: "00000000-0000-4000-8000-000000000003",
  workload_name: "hello",
  workload_kind: "function",
  workload_deleted: false,
  components: [],
} satisfies Partial<Schemas["UsageCostRow"]>;

it("a function's runs, its idle time and its egress add up to the function's row", async () => {
  const runs = [1_301, 1_190, 1_098];
  const egress = 4_000;
  const billed = 167_172;
  const idle = billed - egress - runs.reduce((sum, cost) => sum + cost, 0);
  fetchMock.mockImplementation(async (input) => {
    const byTask = new URL((input as Request).url).searchParams.get("group_by") === "task";
    const rows: Schemas["UsageCostRow"][] = byTask
      ? [
          { ...hello, cost_nanos: idle },
          { ...hello, category: "network", cost_nanos: egress },
          ...runs.map((cost, n) => ({
            ...hello,
            task_id: `00000000-0000-4000-8000-0000000001${n}0`,
            cost_nanos: cost,
          })),
        ]
      : [{ ...hello, cost_nanos: billed }];
    return Response.json({
      ...window,
      currency: "USD",
      group_by: "task",
      cost_nanos: billed,
      rows,
    });
  });
  await renderWorkspaceRoutes("/w/dev/usage", {
    "/usage/": createFileRoute("/w/$workspace/usage/")({
      component: () => (
        <UsageRows
          window={window}
          scope={{ groupBy: "workload", appId: hello.app_id, workspaceId: hello.workspace_id }}
          currency="USD"
        />
      ),
    }),
  });

  const row = (await screen.findByText("hello")).closest("details")!;
  expect(row).toHaveTextContent("$0.000167172");
  row.open = true;
  fireEvent(row, new Event("toggle"));

  expect(await within(row).findAllByText(/^Task /)).toHaveLength(3);
  expect(within(row).getByText("Idle").parentElement).toHaveTextContent("$0.000159583");
  expect(within(row).getByText("Network egress").parentElement).toHaveTextContent("$0.000004");
});
