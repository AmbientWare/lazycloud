import { createFileRoute } from "@tanstack/react-router";
import { act, fireEvent, screen } from "@testing-library/react";
import { beforeEach, expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { stubFetch } from "@/test/fetch";
import { workload as workloadFixture } from "@/test/fixtures";
import { stubResizeObserver } from "@/test/resize-observer";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { Route as WorkloadRoute } from "./$app_.workloads.$kind.$name";

const fetchMock = stubFetch();
beforeEach(stubResizeObserver);

const notFound = () => Response.json({ code: "not_found", message: "not found" }, { status: 404 });

it("calls a workload the server does not deploy not found", async () => {
  fetchMock.mockImplementation(async () => notFound());
  await renderWorkspaceRoutes("/w/dev/apps/reports/workloads/pod/box", {
    "/apps/$app/workloads/$kind/$name": WorkloadRoute,
  });

  expect(await screen.findByText("No deployed workload named box in this app")).toBeVisible();
});

it("leaves the page of a workload it deleted without reading the workload again", async () => {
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
  let deleted = false;
  const readsAfterDelete: string[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (request.method === "DELETE") {
      deleted = true;
      return new Response(null, { status: 204 });
    }
    if (deleted) {
      readsAfterDelete.push(path);
      return notFound();
    }
    if (path === workloadPath) return Response.json(detail);
    if (path === `${workloadPath}/versions`) return Response.json({ versions: [version] });
    return Response.json({ containers: [] });
  });
  await renderWorkspaceRoutes("/w/dev/apps/audit_k_demo/workloads/pod/audit-k-pod", {
    "/apps/$app/workloads/$kind/$name": WorkloadRoute,
    "/apps/$app": createFileRoute("/w/$workspace/apps/$app")({ component: () => <p>App page</p> }),
  });

  fireEvent.mouseDown(await screen.findByRole("tab", { name: "Versions" }));
  fireEvent.click(await screen.findByRole("button", { name: "Delete deployment v1" }));
  await act(async () =>
    fireEvent.click(screen.getByRole("button", { name: "Confirm: Delete deployment v1" })),
  );

  expect(await screen.findByText("App page")).toBeVisible();
  await act(() => new Promise((resolve) => setTimeout(resolve)));
  expect(readsAfterDelete.filter((path) => path.startsWith(workloadPath))).toEqual([]);
});
