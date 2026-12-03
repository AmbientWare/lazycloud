import { createFileRoute } from "@tanstack/react-router";

export const Route = createFileRoute("/platform")({
  head: () => ({
    meta: [
      { title: "LazyCloud | Platform" },
      {
        name: "description",
        content:
          "How LazyCloud works: one Python definition from laptop to production, compute on LazyCloud, your AWS account or your own machines, and typed clients for deployed workloads.",
      },
    ],
  }),
});
