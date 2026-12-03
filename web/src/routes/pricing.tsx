import { createFileRoute } from "@tanstack/react-router";

export const Route = createFileRoute("/pricing")({
  head: () => ({
    meta: [
      { title: "LazyCloud | Pricing" },
      {
        name: "description",
        content:
          "Per-second compute rates for LazyCloud and connected capacity, plus volume storage and network egress pricing.",
      },
    ],
  }),
});
