import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { stubFetch } from "@/test/fetch";
import { workload as workloadFixture } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";

import { DevboxActions } from "./DevboxDetail";
import { PodActions } from "./PodActions";

const workload = workloadFixture({
  id: "11111111-1111-4111-8111-111111111111",
  app: "tools",
  name: "box",
  kind: "pod",
});

const fetchMock = stubFetch();

it.each([
  {
    name: "a devbox that is still starting",
    Actions: DevboxActions,
    status: {
      deployment_id: workload.id,
      name: "box",
      app: "tools",
      ssh_command: "lazycloud devbox box ssh",
      ssh_host: "box.tools.dev",
      state: "starting",
      phase: "pulling_image",
      open_connections: 0,
    } satisfies Schemas["Devbox"],
    button: "Cancel",
    path: "devbox/stop",
  },
  {
    name: "a pod deployment",
    Actions: PodActions,
    status: { ...workload, state: "stopped" } satisfies Schemas["Workload"],
    button: "Stop",
    path: "stop",
  },
])("stops $name from its header", async ({ Actions, status, button, path }) => {
  const posts: string[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    if (request.method === "POST") posts.push(new URL(request.url).pathname);
    return Response.json(status);
  });
  render(<Actions workspace="dev" workload={workload} />, { wrapper: queryClientWrapper() });

  fireEvent.click(await screen.findByRole("button", { name: button }));

  await waitFor(() =>
    expect(posts).toEqual([`/v1/workspaces/dev/apps/tools/workloads/pod/box/${path}`]),
  );
});
