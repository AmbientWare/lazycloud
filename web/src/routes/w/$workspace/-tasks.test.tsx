import { fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { openStreamResponse, stubFetch } from "@/test/fetch";
import { statusCounts } from "@/test/fixtures";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { Route as TaskRoute } from "./apps/$app_.workloads.$kind.$name.tasks.$taskId";
import { Route as TasksRoute } from "./tasks";

const fetchMock = stubFetch();

const taskId = "55555555-5555-4555-8555-555555555555";

function task(overrides: Partial<Schemas["Task"]> = {}): Schemas["Task"] {
  return {
    id: taskId,
    app: "audit_k_demo",
    function: "hello",
    release_id: "44444444-4444-4444-8444-444444444444",
    status: "running",
    attempts: 1,
    max_attempts: 1,
    preemptions: 0,
    root_task_id: taskId,
    created_at: "2026-12-11T06:10:00Z",
    started_at: "2026-12-11T06:10:02Z",
    ...overrides,
  };
}

function serve(shown: Schemas["Task"]) {
  const reads: URL[] = [];
  const posts: string[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const url = new URL(request.url);
    if (request.method === "POST") {
      posts.push(url.pathname);
      return Response.json({ ...shown, status: "cancelled" });
    }
    reads.push(url);
    if (url.pathname.endsWith("/logs")) {
      return url.searchParams.get("follow") === "true"
        ? openStreamResponse("application/x-ndjson").response
        : new Response("", { headers: { "Content-Type": "application/x-ndjson" } });
    }
    if (url.pathname.endsWith(`/tasks/${taskId}`)) return Response.json(shown);
    if (url.pathname.endsWith("/metrics/tasks")) {
      const counts = statusCounts({ succeeded: 9, failed: 3 });
      return Response.json({
        start: "2026-12-10T06:00:00Z",
        end: "2026-12-11T06:00:00Z",
        total: 12,
        status_counts: counts,
        failure_rate: 0.25,
      } satisfies Schemas["TaskMetrics"]);
    }
    return Response.json({ tasks: [], apps: [], workloads: [], nodes: [], points: [] });
  });
  return { reads, posts };
}

it("cancels a task only once the cancel is confirmed", async () => {
  const { posts } = serve(task());
  const workload = "/apps/$app/workloads/$kind/$name";
  await renderWorkspaceRoutes(`/w/dev/apps/audit_k_demo/workloads/function/hello/tasks/${taskId}`, {
    [`${workload}/tasks/$taskId`]: TaskRoute,
  });

  fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
  expect(screen.getByRole("dialog", { name: "Cancel hello?" })).toHaveTextContent(taskId);
  expect(posts).toEqual([]);
  fireEvent.click(screen.getByRole("button", { name: "Cancel task" }));

  await waitFor(() => expect(posts).toEqual([`/v1/workspaces/dev/tasks/${taskId}/cancel`]));
});

it("the tasks header counts what the app, workload and status filters select", async () => {
  const { reads } = serve(task());
  await renderWorkspaceRoutes("/w/dev/tasks?app=audit_k_demo&workload=hello&status=failed", {
    "/tasks": TasksRoute,
  });

  expect(await screen.findByText("3 failed")).toBeVisible();
  expect(screen.queryByText("12 tasks")).not.toBeInTheDocument();
  await waitFor(() => {
    const metrics = reads.find((url) => url.pathname.endsWith("/metrics/tasks"));
    expect(metrics?.searchParams.get("app")).toBe("audit_k_demo");
    expect(metrics?.searchParams.get("function")).toBe("hello");
  });
});
