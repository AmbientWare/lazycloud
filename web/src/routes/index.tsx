import { createFileRoute } from "@tanstack/react-router";

export const Route = createFileRoute("/")({
  head: () => ({
    meta: [
      { title: "LazyCloud | Infrastructure for agentic development" },
      {
        name: "description",
        content:
          "Define APIs, scheduled jobs, and GPU workloads in your own code. Test it locally and deploy it with the LazyCloud CLI, your CI pipeline, or a coding agent.",
      },
    ],
  }),
});
