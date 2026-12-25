import { createFileRoute } from "@tanstack/react-router";

export const Route = createFileRoute("/")({
  head: () => ({
    meta: [
      { title: "LazyCloud | Infrastructure for agentic development" },
      {
        name: "description",
        content:
          "Define APIs, scheduled jobs, and GPU workloads in Python or Go. Test locally and deploy the same code with the LazyCloud CLI, your CI pipeline, or a coding agent.",
      },
    ],
  }),
});
