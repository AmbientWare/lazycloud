import { app, workload } from "@/test/fixtures";
import { testQueryClient } from "@/test/query-client";
import { afterEach, expect, it, vi } from "vitest";

import { appSummariesQueryOptions } from "./apps";

afterEach(() => vi.unstubAllGlobals());

it("builds every app's card from complete lists and never reads containers", async () => {
  const requests: URL[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input) => {
      const url = new URL((input as Request).url);
      requests.push(url);
      const cursor = url.searchParams.get("cursor");
      if (url.pathname.endsWith("/apps")) {
        return Response.json(
          cursor
            ? { apps: [app({ id: "shop-id", name: "shop", running_containers: 2 })] }
            : {
                apps: [app({ id: "blog-id", name: "blog", running_containers: 3 })],
                next_cursor: "blog",
              },
        );
      }
      if (url.pathname.endsWith("/workloads")) {
        return Response.json(
          cursor
            ? {
                workloads: [
                  workload({
                    id: "shop-checkout",
                    app: "shop",
                    name: "checkout",
                    deployed_at: "2026-07-10T12:00:00Z",
                  }),
                ],
              }
            : {
                workloads: [
                  workload({
                    id: "blog-render",
                    app: "blog",
                    name: "render",
                    deployed_at: "2026-07-09T12:00:00Z",
                  }),
                  workload({
                    id: "blog-publish",
                    app: "blog",
                    name: "publish",
                    deployed_at: "2026-07-10T09:00:00Z",
                  }),
                ],
                next_cursor: "blog/render",
              },
        );
      }
      return Response.json({
        window_seconds: 3600,
        start: "2026-07-09T13:00:00Z",
        end: "2026-07-10T13:00:00Z",
        series: [{ app: "shop", total: 4, buckets: [] }],
      });
    }),
  );

  const summaries = await testQueryClient().fetchQuery(appSummariesQueryOptions("dev"));

  expect(summaries.map((item) => item.app.name)).toEqual(["blog", "shop"]);
  expect(summaries.map((item) => item.app.running_containers)).toEqual([3, 2]);
  expect(summaries[0]?.workloads.map((item) => item.name)).toEqual(["publish", "render"]);
  expect(summaries[1]?.workloads.map((item) => item.name)).toEqual(["checkout"]);
  expect(summaries[1]?.activity?.total).toBe(4);
  expect(requests.some((url) => url.pathname.includes("/containers"))).toBe(false);
});
