import { createFileRoute } from "@tanstack/react-router";
import { act, screen, within } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";
import { stubFetch } from "@/test/fetch";
import { testQueryClient } from "@/test/query-client";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { UsageBreakdown } from "./UsageBreakdown";
import { usageRange } from "./ranges";

const fetchMock = stubFetch();

const place = {
  workspaceId: "00000000-0000-4000-8000-000000000001",
  appId: "00000000-0000-4000-8000-000000000002",
  workloadId: "00000000-0000-4000-8000-000000000003",
};
const hello = {
  workspace_id: place.workspaceId,
  workspace_name: "dev",
  workspace_deleted: false,
  app_id: place.appId,
  app_name: "greeter",
  workload_id: place.workloadId,
  workload_name: "hello",
  workload_kind: "function",
  workload_deleted: false,
  components: [],
} satisfies Partial<Schemas["UsageCostRow"]>;

it("a function's page lists its runs, its idle time and its egress, charts only the function, and stays when a refresh fails", async () => {
  const range = usageRange("month", new Date("2026-12-28T12:00:00Z"));
  const asked: URLSearchParams[] = [];
  fetchMock.mockImplementation(async (input) => {
    const url = new URL((input as Request).url);
    asked.push(url.searchParams);
    if (url.pathname.endsWith("/cost-series")) {
      return Response.json({
        ...range.window,
        currency: "USD",
        bucket: "day",
        cost_nanos: 60_000_000,
        subscription_credit_nanos: 0,
        sections: [{ section: "app", cost_nanos: 60_000_000 }],
        intervals: [],
      } satisfies Schemas["UsageCostSeries"]);
    }
    return Response.json({
      ...range.window,
      currency: "USD",
      group_by: "task",
      cost_nanos: 60_000_000,
      rows: [
        { ...hello, cost_nanos: 30_000_000 },
        { ...hello, category: "network", cost_nanos: 20_000_000 },
        { ...hello, task_id: "00000000-0000-4000-8000-000000000100", cost_nanos: 10_000_000 },
      ],
    } satisfies Schemas["UsageCostPage"]);
  });
  const queryClient = testQueryClient();
  await renderWorkspaceRoutes(
    "/w/dev/usage",
    {
      "/usage/": createFileRoute("/w/$workspace/usage/")({
        component: () => <UsageBreakdown range={range} section="app" place={place} />,
      }),
    },
    queryClient,
  );

  const row = async (name: RegExp) => (await screen.findByText(name)).closest("tr")!;
  expect(await row(/^Task /)).toHaveTextContent("$0.01");
  expect(await row(/^Idle$/)).toHaveTextContent("$0.03");
  expect(await row(/^Network egress$/)).toHaveTextContent("$0.02");
  const path = within(screen.getByRole("navigation", { name: "Usage path" }));
  expect(path.getByRole("link", { name: "greeter" })).toBeInTheDocument();
  expect(asked).toHaveLength(2);
  for (const query of asked) expect(query.get("workload_id")).toBe(place.workloadId);

  fetchMock.mockImplementation(async () => Response.json({}, { status: 503 }));
  await act(() => queryClient.invalidateQueries({ queryKey: accountQueryKeys.usage.root() }));
  expect(await row(/^Idle$/)).toHaveTextContent("$0.03");
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});
