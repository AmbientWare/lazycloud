import { act, fireEvent, screen, within } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { stubFetch } from "@/test/fetch";
import { stubResizeObserver } from "@/test/resize-observer";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { Route as SandboxRoute } from "./$containerId";

vi.mock("@/components/shared/Terminal", () => ({ Terminal: () => null }));

const fetchMock = stubFetch();
beforeEach(stubResizeObserver);

const containerId = "33333333-3333-4333-8333-333333333333";
const containerPath = `/v1/workspaces/dev/containers/${containerId}`;

function sandbox(overrides: Partial<Schemas["Container"]> = {}): Schemas["Container"] {
  return {
    id: containerId,
    app: "audit_k_demo",
    function: "scratch",
    release_id: "44444444-4444-4444-8444-444444444444",
    state: "ready",
    slots: 1,
    running_tasks: 0,
    cpu_millis: 1000,
    memory_mib: 1024,
    created_at: "2026-12-11T07:00:00Z",
    ready_at: "2026-12-11T07:00:05Z",
    expires_at: "2099-01-01T00:00:00Z",
    ...overrides,
  };
}

const processes: Schemas["ProcessSummary"][] = [
  { process_id: "p-sleep", pid: 41, command: "sleep 600", running: true },
  { process_id: "p-done", pid: 40, command: "sleep 300", running: false, exit_code: 143 },
];

function serve(shown: Schemas["Container"]) {
  const posts: string[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (request.method === "POST") {
      posts.push(path);
      return Response.json(path.endsWith("/stop") ? { ...shown, state: "stopped" } : {});
    }
    if (path === `${containerPath}/processes`) return Response.json({ processes });
    if (path === containerPath) return Response.json(shown);
    return Response.json({});
  });
  return posts;
}

function openSandbox() {
  return renderWorkspaceRoutes(`/w/dev/sandboxes/${containerId}`, {
    "/sandboxes/$containerId": SandboxRoute,
  });
}

it("stops a sandbox only once the stop is confirmed", async () => {
  const posts = serve(sandbox());
  await openSandbox();

  fireEvent.click(await screen.findByRole("button", { name: "Stop" }));
  expect(screen.getByRole("dialog", { name: "Stop scratch?" })).toHaveTextContent(containerId);
  expect(posts).toEqual([]);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Stop sandbox" })));

  expect(posts).toEqual([`${containerPath}/stop`]);
});

it("stops a process only once the stop is confirmed, and marks one that exited", async () => {
  const posts = serve(sandbox());
  await openSandbox();
  fireEvent.mouseDown(await screen.findByRole("tab", { name: "Processes" }));

  const exited = (await screen.findByText("sleep 300")).parentElement!;
  expect(exited).toHaveTextContent("Exited 143");
  expect(within(exited).queryByRole("button")).not.toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Stop process 41" }));
  expect(screen.getByRole("dialog", { name: "Stop process 41?" })).toHaveTextContent("sleep 600");
  expect(posts).toEqual([]);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Stop process" })));

  expect(posts).toEqual([`${containerPath}/processes/p-sleep/kill`]);
});

it("shows no expiry and no version for a stopped sandbox that has neither", async () => {
  serve(sandbox({ state: "stopped", stopped_at: "2026-12-11T07:04:03Z" }));
  await openSandbox();

  const facts = (await screen.findByText("Uptime")).closest("dl")!;
  expect(facts).not.toHaveTextContent("Expires");
  expect(facts).not.toHaveTextContent("Version");
});
