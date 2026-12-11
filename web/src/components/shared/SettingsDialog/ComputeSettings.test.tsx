import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { WorkspaceContext } from "@/lib/workspace-context";
import { stubFetch } from "@/test/fetch";
import { billingAccount, workspace } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";

import { ComputeSettings } from "./ComputeSettings";

const fetchMock = stubFetch();

const machineId = "77777777-7777-4777-8777-777777777777";

function machine(overrides: Partial<Schemas["Machine"]> = {}): Schemas["Machine"] {
  return {
    id: machineId,
    name: "audit-k-machine",
    workspaces: ["dev"],
    placement: `machine:${machineId}`,
    provider: "agent",
    lifecycle: "requested",
    lifecycle_message: "Waiting for the host to join",
    lifecycle_at: "2026-12-11T06:50:00Z",
    cpu: 0,
    memory: 0,
    gpu: "",
    gpu_count: 0,
    connected: false,
    schedulable: false,
    capacity_state: "cordoned",
    capacity_reason: "",
    preflight_checks: [],
    remediation: [],
    agent_version: "",
    created_at: "2026-12-11T06:50:00Z",
    updated_at: "2026-12-11T06:50:00Z",
    ...overrides,
  };
}

function serve() {
  let machines = [machine()];
  const deletes: string[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (request.method === "DELETE") {
      deletes.push(path);
      machines = [];
      return new Response(null, { status: 204 });
    }
    if (path === "/v1/machines") return Response.json({ machines });
    if (path === "/v1/billing") return Response.json(billingAccount());
    if (path === "/v1/compute/instances") return Response.json({ instances: [] });
    if (path === "/v1/aws-connection") return Response.json({});
    return Response.json({ instances: { total: 0, ready: 0, pending: 0, degraded: 0 } });
  });
  return deletes;
}

it("removes a machine that never joined, once the removal is confirmed", async () => {
  const deletes = serve();
  const current = workspace("workspace-1", "dev");
  render(
    <WorkspaceContext.Provider value={{ workspace: current, workspaces: [current] }}>
      <ComputeSettings onUpgrade={() => {}} />
    </WorkspaceContext.Provider>,
    { wrapper: queryClientWrapper() },
  );

  fireEvent.click(await screen.findByRole("button", { name: "Remove audit-k-machine" }));
  expect(screen.getByRole("dialog", { name: "Remove audit-k-machine?" })).toBeVisible();
  expect(deletes).toEqual([]);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Remove machine" })));

  expect(deletes).toEqual([`/v1/machines/${machineId}`]);
  expect(await screen.findByText("No self-hosted machines connected")).toBeVisible();
});
