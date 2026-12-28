import { createFileRoute } from "@tanstack/react-router";
import { fireEvent, screen, within } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { apiError, stubFetch } from "@/test/fetch";
import { workload as workloadFixture } from "@/test/fixtures";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { Route as WorkloadRoute } from "./$app_.workloads.$kind.$name";

const fetchMock = stubFetch();

it("deletes a workload once confirmed and leaves its page", async () => {
  const workloadPath = "/v1/workspaces/dev/apps/audit_k_demo/workloads/pod/audit-k-pod";
  const pod = workloadFixture({
    app: "audit_k_demo",
    name: "audit-k-pod",
    kind: "pod",
    version: 1,
    scaling: { min_containers: 0, max_containers: 1 },
  });
  const detail = {
    workload: pod,
    release: {
      id: "44444444-4444-4444-8444-444444444444",
      name: pod.name,
      version: 1,
      created_at: pod.created_at,
      spec: {
        kind: "pod",
        name: pod.name,
        source: {},
        image: {},
        resources: { cpu_millis: 1000, memory_mib: 256 },
      },
    },
  } as Schemas["WorkloadDetail"];
  const version: Schemas["Version"] = {
    release_id: detail.release.id,
    version: 1,
    active: true,
    created_at: pod.created_at,
  };
  const deletes: string[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (request.method === "DELETE") {
      deletes.push(path);
      return new Response(null, { status: 204 });
    }
    if (deletes.length > 0) return apiError(404, "not_found", "not found");
    if (path === workloadPath) return Response.json(detail);
    if (path === `${workloadPath}/versions`) return Response.json({ versions: [version] });
    return Response.json({ containers: [] });
  });
  await renderWorkspaceRoutes("/w/dev/apps/audit_k_demo/workloads/pod/audit-k-pod", {
    "/apps/$app/workloads/$kind/$name": WorkloadRoute,
    "/apps/$app": createFileRoute("/w/$workspace/apps/$app")({ component: () => <p>App page</p> }),
  });

  fireEvent.mouseDown(await screen.findByRole("tab", { name: "Versions" }));
  fireEvent.click(await screen.findByRole("button", { name: "Delete workload" }));
  expect(deletes).toEqual([]);
  fireEvent.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Delete workload" }),
  );

  expect(await screen.findByText("App page")).toBeVisible();
  expect(deletes).toHaveLength(1);
});
